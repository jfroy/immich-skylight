package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"

	specs "github.com/jfroy/immich-skylight/api"
	"github.com/jfroy/immich-skylight/internal/api/oas"
	"github.com/jfroy/immich-skylight/internal/state"
	"github.com/jfroy/immich-skylight/web"
)

// MaxBodyBytes bounds control-plane request bodies.
const MaxBodyBytes = 64 << 10

// ServerOptions configures the control-plane HTTP handler.
type ServerOptions struct {
	Handler *Handler
	// Audit records mutating requests (redacted); may be nil in tests.
	Audit       *state.State
	DocsEnabled bool
	Logger      *slog.Logger
}

// SpecJSON returns the OpenAPI document as JSON (converted from the
// authored YAML once).
var SpecJSON = sync.OnceValues(func() ([]byte, error) {
	var doc any
	if err := yaml.Unmarshal(specs.Spec, &doc); err != nil {
		return nil, fmt.Errorf("parsing openapi.yaml: %w", err)
	}
	return json.Marshal(doc)
})

// NewServer builds the control-plane handler: the generated API under
// /api/v1, the spec at /openapi.json and bundled Swagger UI at /docs. All of
// it requires authentication; responses are no-store, cross-origin use is
// not enabled (no CORS headers), and bodies are bounded.
func NewServer(o ServerOptions) (http.Handler, error) {
	log := o.Logger
	if log == nil {
		log = slog.Default()
	}
	h := o.Handler
	apiSrv, err := oas.NewServer(h, h,
		oas.WithErrorHandler(func(ctx context.Context, w http.ResponseWriter, r *http.Request, err error) {
			status, code := http.StatusBadRequest, "invalid_request"
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				status, code = http.StatusRequestEntityTooLarge, "too_large"
			}
			writeProblem(w, status, code, err.Error())
		}),
		oas.WithNotFound(func(w http.ResponseWriter, r *http.Request) {
			writeProblem(w, http.StatusNotFound, "not_found", "no such route")
		}),
		oas.WithMethodNotAllowed(func(w http.ResponseWriter, r *http.Request, allowed string) {
			w.Header().Set("Allow", allowed)
			writeProblem(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		}),
	)
	if err != nil {
		return nil, err
	}
	spec, err := SpecJSON()
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("/api/v1/", apiSrv)
	serveSpec := h.docsAuth(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(spec)
	})
	mux.Handle("GET /openapi.json", serveSpec)
	if o.DocsEnabled {
		docs, _ := fs.Sub(web.Docs, "docs")
		mux.Handle("GET /docs/openapi.json", serveSpec)
		mux.Handle("GET /docs", http.RedirectHandler("/docs/", http.StatusFound))
		mux.Handle("GET /docs/", h.docsAuth(docsHandler(docs)))
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeProblem(w, http.StatusNotFound, "not_found", "no such route")
	})
	return h.middleware(mux, o.Audit, log), nil
}

func writeProblem(w http.ResponseWriter, status int, code, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	if status == http.StatusUnauthorized && w.Header().Get("WWW-Authenticate") == "" {
		w.Header().Set("WWW-Authenticate", `Bearer realm="immich-skylight"`)
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(newProblem(status, code, detail))
}

// statusWriter captures the status for auditing and adds the bearer
// challenge to 401 responses produced by the generated server.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
		if code == http.StatusUnauthorized && s.Header().Get("WWW-Authenticate") == "" {
			s.Header().Set("WWW-Authenticate", `Bearer realm="immich-skylight"`)
		}
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.WriteHeader(http.StatusOK)
	}
	return s.ResponseWriter.Write(b)
}

func (h *Handler) middleware(next http.Handler, audit *state.State, log *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdr := w.Header()
		hdr.Set("Cache-Control", "no-store")
		hdr.Set("X-Content-Type-Options", "nosniff")
		hdr.Set("Referrer-Policy", "no-referrer")
		hdr.Set("X-Frame-Options", "DENY")
		hdr.Set("Cross-Origin-Resource-Policy", "same-origin")
		hdr.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; font-src 'self' data:; form-action 'none'; frame-ancestors 'none'; base-uri 'none'")
		if r.URL.Query().Has("access_token") || r.URL.Query().Has("token") {
			writeProblem(w, http.StatusBadRequest, "token_in_query", "credentials are never accepted in query strings")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, MaxBodyBytes)
		// Record which principal the presented bearer maps to so 401 and
		// 403 can be told apart for insufficient roles.
		if tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
			if p := h.principalOf(strings.TrimSpace(tok)); p != "" {
				r = r.WithContext(context.WithValue(r.Context(), presentedKey, p))
			}
		}
		sw := &statusWriter{ResponseWriter: w}
		start := time.Now()
		next.ServeHTTP(sw, r)
		if r.Method != http.MethodGet && r.Method != http.MethodHead && audit != nil {
			p, _ := r.Context().Value(presentedKey).(string)
			if p == "" {
				p = "anonymous"
			}
			_ = audit.Audit(context.WithoutCancel(r.Context()), state.AuditEntry{
				At: time.Now(), Principal: p, Method: r.Method, Route: r.URL.Path, Status: sw.status,
				Detail: fmt.Sprintf("took=%s", time.Since(start).Round(time.Millisecond)),
			})
		}
		if sw.status >= 500 {
			log.Warn("control API request failed", "method", r.Method, "path", r.URL.Path, "status", sw.status)
		}
	})
}

// docsAuth protects the spec and docs. Browsers cannot attach bearer tokens
// to page loads, so HTTP Basic is also accepted here (any username; the
// password is the reader or operator token). Basic is never accepted on
// /api/v1: API calls always need an explicit bearer token, so an ambient
// browser credential cannot authorize mutations.
func (h *Handler) docsAuth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		ok := false
		if tok, found := strings.CutPrefix(auth, "Bearer "); found {
			ok = h.principalOf(strings.TrimSpace(tok)) != ""
		} else if b, found := strings.CutPrefix(auth, "Basic "); found {
			if raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b)); err == nil {
				if _, pw, cut := strings.Cut(string(raw), ":"); cut {
					ok = h.principalOf(pw) != ""
				}
			}
		}
		if !ok {
			w.Header().Set("WWW-Authenticate", `Basic realm="immich-skylight docs", charset="UTF-8"`)
			writeProblem(w, http.StatusUnauthorized, "unauthorized", "control-plane credentials are required")
			return
		}
		next(w, r)
	})
}

// docsHandler serves the bundled Swagger UI, decompressing pre-gzipped
// assets for clients that do not accept gzip.
func docsHandler(docs fs.FS) http.HandlerFunc {
	types := map[string]string{".html": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8"}
	return func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/docs/")
		if name == "" {
			name = "index.html"
		}
		if strings.Contains(name, "/") || strings.HasPrefix(name, ".") {
			writeProblem(w, http.StatusNotFound, "not_found", "not found")
			return
		}
		ext := name[strings.LastIndexByte(name, '.'):]
		ct, known := types[ext]
		if !known {
			writeProblem(w, http.StatusNotFound, "not_found", "not found")
			return
		}
		w.Header().Set("Content-Type", ct)
		if b, err := fs.ReadFile(docs, name); err == nil {
			_, _ = w.Write(b)
			return
		}
		gz, err := fs.ReadFile(docs, name+".gz")
		if err != nil {
			writeProblem(w, http.StatusNotFound, "not_found", "not found")
			return
		}
		w.Header().Add("Vary", "Accept-Encoding")
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(gz)
			return
		}
		zr, err := gzip.NewReader(bytes.NewReader(gz))
		if err != nil {
			writeProblem(w, http.StatusInternalServerError, "internal", "corrupt asset")
			return
		}
		_, _ = io.Copy(w, zr)
	}
}
