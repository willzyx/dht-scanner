// Package web serves the list of discovered torrents: a JSON API and one page
// that shows the latest finds and keeps itself up to date. Everything but the
// login form requires a session, which is opened with the password the scanner
// was started with.
//
// The server speaks plain HTTP. Anything beyond localhost needs a TLS reverse
// proxy in front of it.
package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"dht-scanner/store"
)

//go:embed static
var staticFiles embed.FS

const (
	sessionCookie = "session"
	sessionTTL    = 7 * 24 * time.Hour
	maxSessions   = 1000

	// A client gets this many wrong passwords per window before it is told
	// to wait.
	maxFailures   = 5
	failureWindow = time.Minute
	maxClients    = 10_000 // tracked for failures at once

	defaultLimit = 50
	maxLimit     = 200
	// previewFiles is how many files a torrent carries in a listing; the rest
	// of those kept come with the torrent's own URL.
	previewFiles = 5
)

// Config configures a Server.
type Config struct {
	// Addr is the TCP address to listen on, e.g. "127.0.0.1:8468".
	Addr string
	// Password opens a session. It must not be empty.
	Password string
	// Store is where the torrents are read from.
	Store *store.Store
	// Status returns the scanner's current counters, as a value that
	// encodes to a JSON object. It is served as it is.
	Status func() any
	// SetCrawling pauses (false) or resumes (true) the scanner. The new state
	// must show in what Status returns.
	SetCrawling func(enabled bool) error
}

// Server is the HTTP server. Create one with New and start it with Run.
type Server struct {
	cfg      Config
	password [sha256.Size]byte
	login    *template.Template
	static   fs.FS

	mu       sync.Mutex
	sessions map[string]time.Time // token -> expiry
	failures map[string]*failure  // client address -> recent wrong passwords
}

type failure struct {
	count int
	since time.Time
}

// New checks the configuration and prepares the server.
func New(cfg Config) (*Server, error) {
	if cfg.Password == "" {
		return nil, errors.New("web: the password is empty; set WEB_PASSWORD")
	}
	if cfg.Store == nil || cfg.Status == nil || cfg.SetCrawling == nil {
		return nil, errors.New("web: Store, Status and SetCrawling are required")
	}
	static, err := fs.Sub(staticFiles, "static")
	if err != nil {
		return nil, err
	}
	login, err := template.ParseFS(static, "login.html")
	if err != nil {
		return nil, err
	}
	return &Server{
		cfg:      cfg,
		password: sha256.Sum256([]byte(cfg.Password)),
		login:    login,
		static:   static,
		sessions: make(map[string]time.Time),
		failures: make(map[string]*failure),
	}, nil
}

// Run serves until ctx is cancelled, then shuts down and returns nil. By then
// no request is being handled any more, so the caller may close the store.
func (s *Server) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    16 << 10,
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	// Shutdown waits for the requests in flight; the ones still not done when
	// the time is up are cut off.
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil {
		srv.Close()
	}
	return nil
}

// Handler returns the server's routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	// The login form and the files it needs are the only things served
	// without a session. The script and the style sheet hold no data.
	mux.HandleFunc("GET /login", s.loginForm)
	mux.HandleFunc("POST /login", s.loginSubmit)
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(s.static)))
	// The pages name their icon themselves; this is for whatever asks at the
	// address browsers have always tried first.
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, s.static, "favicon.svg")
	})

	mux.HandleFunc("POST /logout", s.logout)
	mux.Handle("GET /{$}", s.page(s.index))
	mux.Handle("GET /api/torrents", s.api(s.listTorrents))
	mux.Handle("GET /api/torrents/{infohash}", s.api(s.getTorrent))
	mux.Handle("GET /api/stats", s.api(s.stats))
	mux.Handle("POST /api/crawling", s.api(s.setCrawling))
	return secure(mux)
}

// secure sets the headers that matter for a page showing text written by
// strangers: torrent and file names. No inline script or style is allowed, no
// other origin is contacted, and the page cannot be framed.
func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// Sessions.

func (s *Server) authenticated(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	expiry, ok := s.sessions[c.Value]
	if !ok {
		return false
	}
	if time.Now().After(expiry) {
		delete(s.sessions, c.Value)
		return false
	}
	return true
}

// page guards a handler that serves HTML: without a session the browser is
// sent to the login form.
func (s *Server) page(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.authenticated(r) {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		next(w, r)
	})
}

// api guards a handler that serves JSON: without a session it answers 401,
// which the page's script turns into a visit to the login form.
func (s *Server) api(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.authenticated(r) {
			writeError(w, http.StatusUnauthorized, "not logged in")
			return
		}
		next(w, r)
	})
}

func (s *Server) newSession() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw[:])

	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if len(s.sessions) >= maxSessions {
		for t, expiry := range s.sessions {
			if now.After(expiry) {
				delete(s.sessions, t)
			}
		}
	}
	if len(s.sessions) >= maxSessions {
		// Still full of live sessions: make room by ending one of them.
		for t := range s.sessions {
			delete(s.sessions, t)
			break
		}
	}
	s.sessions[token] = now.Add(sessionTTL)
	return token, nil
}

// Login.

func (s *Server) loginForm(w http.ResponseWriter, r *http.Request) {
	if s.authenticated(r) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.renderLogin(w, http.StatusOK, "")
}

func (s *Server) renderLogin(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := s.login.Execute(w, struct{ Error string }{message}); err != nil {
		log.Printf("web: rendering the login form: %v", err)
	}
}

func (s *Server) loginSubmit(w http.ResponseWriter, r *http.Request) {
	client := clientAddr(r)
	if s.blocked(client) {
		w.Header().Set("Retry-After", strconv.Itoa(int(failureWindow.Seconds())))
		s.renderLogin(w, http.StatusTooManyRequests, "Too many attempts. Wait a minute and try again.")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	given := sha256.Sum256([]byte(r.PostFormValue("password")))
	// Comparing digests in constant time reveals neither the password's
	// content nor its length.
	if subtle.ConstantTimeCompare(given[:], s.password[:]) != 1 {
		s.recordFailure(client)
		s.renderLogin(w, http.StatusUnauthorized, "Wrong password.")
		return
	}

	token, err := s.newSession()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		MaxAge:   int(sessionTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		// A browser drops a Secure cookie that arrives over plain HTTP, so
		// the flag is set only when the request came over TLS, directly or
		// through a proxy that says so.
		Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.mu.Lock()
		delete(s.sessions, c.Value)
		s.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// clientAddr is the address wrong passwords are counted against. Behind a
// reverse proxy every visitor shares the proxy's address and the limit applies
// to all of them together, which errs on the safe side.
func clientAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (s *Server) blocked(client string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.failures[client]
	if !ok {
		return false
	}
	if time.Since(f.since) > failureWindow {
		delete(s.failures, client)
		return false
	}
	return f.count >= maxFailures
}

func (s *Server) recordFailure(client string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if f, ok := s.failures[client]; ok && now.Sub(f.since) <= failureWindow {
		f.count++
		return
	}
	if len(s.failures) >= maxClients {
		for c, f := range s.failures {
			if now.Sub(f.since) > failureWindow {
				delete(s.failures, c)
			}
		}
	}
	if len(s.failures) >= maxClients {
		// Under a flood from many addresses forgetting them all is the only
		// way to stay bounded; each address then gets a fresh allowance.
		clear(s.failures)
	}
	s.failures[client] = &failure{count: 1, since: now}
}

// Pages and API.

func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	http.ServeFileFS(w, r, s.static, "index.html")
}

type fileJSON struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

type torrentJSON struct {
	ID        int64      `json:"id"`
	InfoHash  string     `json:"infohash"`
	FoundAt   string     `json:"found_at"`
	Name      string     `json:"name"`
	TotalSize int64      `json:"total_size"`
	FileCount int        `json:"file_count"`
	Files     []fileJSON `json:"files"`
}

// toJSON converts a stored entry, keeping at most maxFiles of its files; a
// negative maxFiles keeps all that are stored.
func toJSON(e *store.Entry, maxFiles int) torrentJSON {
	n := len(e.Files)
	if maxFiles >= 0 {
		n = min(n, maxFiles)
	}
	files := make([]fileJSON, n)
	for i := range files {
		files[i] = fileJSON{Path: e.Files[i].Path, Size: e.Files[i].Size}
	}
	return torrentJSON{
		ID:        e.ID,
		InfoHash:  hex.EncodeToString(e.InfoHash[:]),
		FoundAt:   e.FoundAt.Format(time.RFC3339),
		Name:      e.Name,
		TotalSize: e.TotalSize,
		FileCount: e.FileCount,
		Files:     files,
	}
}

// listTorrents serves the newest torrents, or with "before" the ones older
// than an id (newest first), or with "after" the ones newer than an id (oldest
// first).
func (s *Server) listTorrents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := defaultLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "limit must be a positive number")
			return
		}
		limit = min(n, maxLimit)
	}

	var (
		entries []store.Entry
		err     error
	)
	switch after, before := q.Get("after"), q.Get("before"); {
	case after != "" && before != "":
		writeError(w, http.StatusBadRequest, "give after or before, not both")
		return
	case after != "":
		id, perr := strconv.ParseInt(after, 10, 64)
		if perr != nil {
			writeError(w, http.StatusBadRequest, "after must be an id")
			return
		}
		entries, err = s.cfg.Store.After(r.Context(), id, limit)
	case before != "":
		id, perr := strconv.ParseInt(before, 10, 64)
		if perr != nil {
			writeError(w, http.StatusBadRequest, "before must be an id")
			return
		}
		entries, err = s.cfg.Store.Before(r.Context(), id, limit)
	default:
		entries, err = s.cfg.Store.Latest(r.Context(), limit)
	}
	if err != nil {
		log.Printf("web: listing torrents: %v", err)
		writeError(w, http.StatusInternalServerError, "database error")
		return
	}

	out := make([]torrentJSON, len(entries))
	for i := range entries {
		out[i] = toJSON(&entries[i], previewFiles)
	}
	writeJSON(w, http.StatusOK, map[string]any{"torrents": out})
}

func (s *Server) getTorrent(w http.ResponseWriter, r *http.Request) {
	var infoHash [20]byte
	raw, err := hex.DecodeString(r.PathValue("infohash"))
	if err != nil || len(raw) != len(infoHash) {
		writeError(w, http.StatusBadRequest, "the info hash must be 40 hex digits")
		return
	}
	copy(infoHash[:], raw)

	entry, err := s.cfg.Store.Get(r.Context(), infoHash)
	if err != nil {
		log.Printf("web: reading torrent %x: %v", infoHash, err)
		writeError(w, http.StatusInternalServerError, "database error")
		return
	}
	if entry == nil {
		writeError(w, http.StatusNotFound, "no such torrent")
		return
	}
	writeJSON(w, http.StatusOK, toJSON(entry, -1))
}

func (s *Server) stats(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.cfg.Status())
}

// setCrawling pauses or resumes the scanner. It is the one request that
// changes something, so besides the session it insists on a JSON body: a page
// on another site cannot send that without the browser asking first, which
// backs up the SameSite cookie against forged requests.
func (s *Server) setCrawling(w http.ResponseWriter, r *http.Request) {
	if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mediaType != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "the body must be application/json")
		return
	}
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.Enabled == nil {
		writeError(w, http.StatusBadRequest, `the body must be {"enabled": true} or {"enabled": false}`)
		return
	}
	if err := s.cfg.SetCrawling(*req.Enabled); err != nil {
		log.Printf("web: switching crawling: %v", err)
		writeError(w, http.StatusInternalServerError, "could not save the setting")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"crawling": *req.Enabled})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	// The encoder escapes <, > and & by default, so a name stays inert even
	// if something were to treat the response as HTML.
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("web: writing a response: %v", err)
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
