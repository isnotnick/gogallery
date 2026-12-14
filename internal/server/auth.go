package server

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const cookieName = "gogallery_session"

// sessionCache avoids a database lookup for every thumbnail request.
type sessionCache struct {
	mu sync.Mutex
	m  map[string]time.Time
}

func (c *sessionCache) get(token string) (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	exp, ok := c.m[token]
	return exp, ok
}

func (c *sessionCache) put(token string, exp time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) > 10000 {
		c.m = map[string]time.Time{}
	}
	c.m[token] = exp
}

func (c *sessionCache) del(token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, token)
}

func passwordMatches(given, want string) bool {
	a := sha256.Sum256([]byte(given))
	b := sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

func newToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// authenticated reports whether the request carries a valid session cookie.
func (s *Server) authenticated(r *http.Request) bool {
	c, err := r.Cookie(cookieName)
	if err != nil || len(c.Value) != 64 {
		return false
	}
	exp, ok := s.sessions.get(c.Value)
	if !ok {
		exp, err = s.store.SessionExpiry(r.Context(), c.Value)
		if err != nil {
			return false
		}
		s.sessions.put(c.Value, exp)
	}
	return time.Now().Before(exp)
}

// requireAuth sends unauthenticated visitors to the login page.
func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.authenticated(r) {
			next.ServeHTTP(w, r)
			return
		}
		accept := r.Header.Get("Accept")
		if r.Method == http.MethodGet && strings.Contains(accept, "text/html") {
			http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
			return
		}
		http.Error(w, "login required", http.StatusUnauthorized)
	})
}

// safeNext only allows redirects to paths on this site.
func safeNext(next string) string {
	if next == "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") {
		return "/"
	}
	return next
}

type loginPage struct {
	basePage
	Next  string
	Error string
}

func (s *Server) handleLoginForm(w http.ResponseWriter, r *http.Request) {
	if s.authenticated(r) {
		http.Redirect(w, r, safeNext(r.URL.Query().Get("next")), http.StatusSeeOther)
		return
	}
	s.render(w, r, "login", &loginPage{basePage: s.base(r, "Sign in"), Next: r.URL.Query().Get("next")})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	next := safeNext(r.PostForm.Get("next"))
	if !passwordMatches(r.PostForm.Get("password"), s.cfg.Password) {
		// Slow down guessing. One failure at a time keeps parallel guessing slow too.
		s.loginMu.Lock()
		time.Sleep(time.Second)
		s.loginMu.Unlock()
		log.Printf("failed login from %s", r.RemoteAddr)
		w.WriteHeader(http.StatusUnauthorized)
		s.render(w, r, "login", &loginPage{basePage: s.base(r, "Sign in"), Next: next, Error: "Incorrect password."})
		return
	}
	token, err := newToken()
	if err != nil {
		s.serverError(w, err)
		return
	}
	exp := time.Now().Add(s.cfg.SessionTTL.Duration)
	if err := s.store.CreateSession(r.Context(), token, exp); err != nil {
		s.serverError(w, err)
		return
	}
	s.sessions.put(token, exp)
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    token,
		Path:     "/",
		Expires:  exp,
		MaxAge:   int(s.cfg.SessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		s.sessions.del(c.Value)
		s.store.DeleteSession(r.Context(), c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}
