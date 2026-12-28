package main

import (
	"bytes"
	"embed"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
)

//go:embed web/templates/*.html web/static/*
var webFS embed.FS

// Server serves the approvals and their static files.
type Server struct {
	deck *Deck
	tmpl *template.Template
	log  *slog.Logger
}

func newHandler(d *Deck, auth *Authenticator, log *slog.Logger) (http.Handler, error) {
	tmpl, err := template.ParseFS(webFS, "web/templates/*.html")
	if err != nil {
		return nil, err
	}
	static, err := fs.Sub(webFS, "web/static")
	if err != nil {
		return nil, err
	}
	s := &Server{deck: d, tmpl: tmpl, log: log}
	app := http.NewServeMux()
	if d.cfg.Consent != nil {
		app.Handle("GET /{$}", http.RedirectHandler(consentBase, http.StatusFound))
		app.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
		s.consentRoutes(app)
	}
	guarded := requireAuth(auth, log, sameOrigin(d.cfg.PublicOrigin, app))
	// Not a ServeMux: it would redirect a path such as //consent/ before the checks.
	return securityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" || r.Method != http.MethodGet && r.Method != http.MethodHead {
			guarded.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write([]byte("ok\n"))
	})), nil
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) render(w http.ResponseWriter, name string, v any) {
	var buf bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&buf, name, v); err != nil {
		s.log.Error("render failed", "template", name, "err", err.Error())
		http.Error(w, "render failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(buf.Bytes())
}
