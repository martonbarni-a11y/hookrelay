// Package api implements hookrelay's HTTP API.
package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/martonbarni-a11y/hookrelay/internal/store"
)

// Options configures the HTTP handler.
type Options struct {
	Store  store.Store
	APIKey string
	Logger *slog.Logger
	// Notify is called after an event is published so delivery can start
	// without waiting for the next poll. Optional.
	Notify func()
	// Static, if set, is served at / (the landing page and dashboard).
	Static fs.FS
}

type server struct {
	store  store.Store
	apiKey []byte
	log    *slog.Logger
	notify func()
	now    func() time.Time
}

// New returns the HTTP handler for the whole service.
func New(opts Options) http.Handler {
	s := &server{
		store:  opts.Store,
		apiKey: []byte(opts.APIKey),
		log:    opts.Logger,
		notify: opts.Notify,
		now:    time.Now,
	}
	if s.notify == nil {
		s.notify = func() {}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	mux.Handle("POST /v1/endpoints", s.authed(s.createEndpoint))
	mux.Handle("GET /v1/endpoints", s.authed(s.listEndpoints))
	mux.Handle("GET /v1/endpoints/{id}", s.authed(s.getEndpoint))
	mux.Handle("DELETE /v1/endpoints/{id}", s.authed(s.deleteEndpoint))
	mux.Handle("POST /v1/events", s.authed(s.publishEvent))
	mux.Handle("GET /v1/events", s.authed(s.listEvents))
	mux.Handle("GET /v1/events/{id}", s.authed(s.getEvent))
	mux.Handle("GET /v1/stats", s.authed(s.stats))

	if opts.Static != nil {
		mux.Handle("GET /", http.FileServerFS(opts.Static))
		mux.HandleFunc("GET /dashboard", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/dashboard.html", http.StatusMovedPermanently)
		})
	}

	return s.recoverPanics(s.logRequests(mux))
}

// handlerFunc is an HTTP handler that returns an error instead of writing
// error responses itself, so every handler reports errors the same way.
type handlerFunc func(w http.ResponseWriter, r *http.Request) error

// apiError is an error with a status code and a message safe to show the
// client.
type apiError struct {
	status  int
	message string
}

func (e *apiError) Error() string { return e.message }

func badRequest(msg string) error { return &apiError{http.StatusBadRequest, msg} }

func (s *server) authed(h handlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(token), s.apiKey) != 1 {
			writeError(w, http.StatusUnauthorized, "missing or invalid API key; send it as 'Authorization: Bearer <key>'")
			return
		}
		if err := h(w, r); err != nil {
			s.handleError(w, r, err)
		}
	})
}

func (s *server) handleError(w http.ResponseWriter, r *http.Request, err error) {
	var ae *apiError
	switch {
	case errors.As(err, &ae):
		writeError(w, ae.status, ae.message)
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	default:
		s.log.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
		writeError(w, http.StatusInternalServerError, "internal server error")
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

const maxBodyBytes = 1 << 20

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return &apiError{http.StatusRequestEntityTooLarge, "request body must be 1 MB or smaller"}
		}
		return badRequest("invalid JSON body: " + err.Error())
	}
	return nil
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (s *server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		if r.URL.Path == "/healthz" {
			return
		}
		s.log.Info("http request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"duration", time.Since(start).Round(time.Microsecond),
		)
	})
}

func (s *server) recoverPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				s.log.Error("panic in handler", "method", r.Method, "path", r.URL.Path, "panic", v)
				writeError(w, http.StatusInternalServerError, "internal server error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}
