package consoleui

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"net"
	"net/http"
	"strings"
)

// The session key.
//
// guard keeps out a web page and a rebound host name, but any local process
// can still call 127.0.0.1:<port>, and the control endpoints run `docker
// compose up` / `down -v` (container control and volume deletion). So the
// server holds a random key for its lifetime, and every request except the
// health probe has to carry it: the browser as a cookie, a script as
// `Authorization: Bearer <key>`.
//
// The browser gets the cookie from the link `w17ctl ui start` opens,
// `/?token=<key>`: the server sets the cookie (HttpOnly, SameSite=Strict) and
// redirects to the same path without the key, so it does not stay in the
// address bar or the history. The key is written to ~/.w17/ui.json, readable
// by its owner only, which is how `ui start` finds it for a server already
// running. A process running as the same user can read that file; the key
// keeps out other users' processes and anything that only reaches the port.

// NewSessionKey is a fresh random key for one server run.
func NewSessionKey() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// WithSessionKey makes every request but the health probe carry key. An
// empty key leaves the server open (tests that exercise the handlers).
func (s *Server) WithSessionKey(key string) *Server {
	s.key = key
	s.handler = guard(s.requireKey(s.mux))
	return s
}

// cookieName is per port: cookies are scoped to the host, not the port, so
// two UIs on one machine must not overwrite each other's.
func cookieName(r *http.Request) string {
	if _, port, err := net.SplitHostPort(r.Host); err == nil && port != "" {
		return "w17ui_" + port
	}
	return "w17ui"
}

func (s *Server) keyMatches(v string) bool {
	return v != "" && subtle.ConstantTimeCompare([]byte(v), []byte(s.key)) == 1
}

func (s *Server) requireKey(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.key == "" || r.URL.Path == "/api/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		api := strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/ws"
		// The link from `ui start`: trade the key for the cookie, then drop it
		// from the URL.
		if q := r.URL.Query(); q.Has("token") && r.Method == http.MethodGet && !api {
			if !s.keyMatches(q.Get("token")) {
				http.Error(w, "forbidden: this link's key is not this server's — open the UI with `w17ctl ui start`", http.StatusForbidden)
				return
			}
			// Not Secure: the server is plain HTTP on loopback, where a Secure
			// cookie would not be sent back at all.
			http.SetCookie(w, &http.Cookie{ //nolint:gosec // G124: plain-HTTP loopback server; HttpOnly + SameSite=Strict set
				Name: cookieName(r), Value: s.key, Path: "/",
				HttpOnly: true, SameSite: http.SameSiteStrictMode,
			})
			// Always the app's root: the request's own path could be
			// `//elsewhere`, a redirect off this server.
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		if c, err := r.Cookie(cookieName(r)); err == nil && s.keyMatches(c.Value) {
			next.ServeHTTP(w, r)
			return
		}
		if b, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && s.keyMatches(b) {
			next.ServeHTTP(w, r)
			return
		}
		http.Error(w, "unauthorized: open the UI with `w17ctl ui start` — its link carries this server's key", http.StatusUnauthorized)
	})
}
