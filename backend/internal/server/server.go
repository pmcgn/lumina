// Package server contains the HTTP layer: WebSocket endpoint, health probes
// and the embedded frontend.
package server

import (
	"context"
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/pmcgn/lumina/internal/backgrounds"
	"github.com/pmcgn/lumina/internal/core"
)

const (
	pingInterval = 15 * time.Second
	writeTimeout = 5 * time.Second
	readLimit    = 64 << 10

	alertBodyLimit = 8 << 10
)

type Server struct {
	hub *core.Hub
	log *slog.Logger
	web fs.FS

	mu         sync.RWMutex
	origins    []string
	background map[string]string // "light"/"dark" -> configured name or path
}

func New(hub *core.Hub, log *slog.Logger, web fs.FS) *Server {
	return &Server{hub: hub, log: log, web: web}
}

// SetAllowedOrigins sets additional allowed WebSocket origin host patterns.
func (s *Server) SetAllowedOrigins(o []string) {
	s.mu.Lock()
	s.origins = o
	s.mu.Unlock()
}

// SetBackgrounds sets the configured background pictures (embedded name or file path, "" = none).
func (s *Server) SetBackgrounds(light, dark string) {
	s.mu.Lock()
	s.background = map[string]string{"light": light, "dark": dark}
	s.mu.Unlock()
}

// serveBackground serves the configured picture of one color scheme. Only the
// two configured files are reachable, never a path from the request.
func (s *Server) serveBackground(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	value := s.background[r.PathValue("variant")]
	s.mu.RUnlock()
	if value == "" {
		http.NotFound(w, r)
		return
	}
	pic, err := backgrounds.Load(value)
	if err != nil {
		s.log.Warn("background picture not available", "err", err)
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", pic.ContentType)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable") // the URL carries a version
	http.ServeContent(w, r, "", pic.ModTime, pic.Reader())
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !s.hub.Ready() {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("/ws", s.serveWS)
	mux.HandleFunc("POST /api/alerts", s.triggerAlert)
	mux.HandleFunc("DELETE /api/alerts/{id}", s.dismissAlert)
	mux.HandleFunc("POST /api/webhooks/vikunja/{connection}", s.vikunjaWebhook)
	mux.HandleFunc("/api/webhooks/", s.webhookMiss)
	mux.HandleFunc("GET /backgrounds/{variant}", s.serveBackground)
	mux.Handle("/", s.static())
	return mux
}

// triggerAlert shows an urgent overlay on all connected dashboards (docs/alerts.md).
func (s *Server) triggerAlert(w http.ResponseWriter, r *http.Request) {
	var req core.AlertRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, alertBodyLimit))
	dec.DisallowUnknownFields() // a typo like "colour" must not silently fall back
	if err := dec.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	id, expires, err := s.hub.TriggerAlert(req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "expiresAt": expires.UTC().Format(time.RFC3339)})
}

// dismissAlert removes an alert early without calling its callback.
func (s *Server) dismissAlert(w http.ResponseWriter, r *http.Request) {
	if err := s.hub.DismissAlert(r.PathValue("id")); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false) // keep the quotes in error texts readable
	enc.Encode(v)
}

func (s *Server) serveWS(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	origins := s.origins
	s.mu.RUnlock()

	// Accept enforces same-origin unless the Origin matches an allowed pattern.
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: origins})
	if err != nil {
		s.log.Warn("websocket upgrade rejected", "remote", r.RemoteAddr, "err", err)
		return
	}
	conn.SetReadLimit(readLimit)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	client := s.hub.NewClient(cancel)
	defer s.hub.RemoveClient(client)
	log := s.log.With("remote", r.RemoteAddr)
	log.Info("client connected")
	defer log.Info("client disconnected")

	go writeLoop(ctx, cancel, conn, client)

	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			break
		}
		var msg core.Envelope
		if err := json.Unmarshal(data, &msg); err != nil {
			log.Warn("bad message", "err", err)
			continue
		}
		s.hub.Handle(client, msg)
	}
	conn.Close(websocket.StatusGoingAway, "")
}

func writeLoop(ctx context.Context, cancel context.CancelFunc, conn *websocket.Conn, c *core.Client) {
	ping := time.NewTicker(pingInterval)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-c.Out():
			wctx, wcancel := context.WithTimeout(ctx, writeTimeout)
			err := conn.Write(wctx, websocket.MessageText, msg)
			wcancel()
			if err != nil {
				cancel()
				return
			}
		case <-ping.C:
			pctx, pcancel := context.WithTimeout(ctx, 2*pingInterval)
			err := conn.Ping(pctx)
			pcancel()
			if err != nil {
				cancel()
				return
			}
		}
	}
}

// static serves the embedded SPA; unknown paths fall back to index.html.
func (s *Server) static() http.Handler {
	files := http.FileServer(http.FS(s.web))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if p == "" {
			p = "index.html"
		}
		if _, err := fs.Stat(s.web, p); err != nil {
			r.URL.Path = "/"
			p = "index.html"
		}
		if strings.HasPrefix(p, "assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		files.ServeHTTP(w, r)
	})
}
