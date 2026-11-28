package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dht-scanner/metadata"
	"dht-scanner/store"
)

const password = "correct horse"

type fixture struct {
	t      *testing.T
	store  *store.Store
	url    string
	client *http.Client // keeps cookies, does not follow redirects

	// The scanner's switch as the server sees it.
	crawling    atomic.Bool
	switchError atomic.Value // error for SetCrawling to return, if set
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	f := &fixture{t: t, store: db}
	f.crawling.Store(true)
	srv, err := New(Config{
		Addr:     "127.0.0.1:0",
		Password: password,
		Store:    db,
		Status:   func() any { return map[string]any{"stored": 7, "crawling": f.crawling.Load()} },
		SetCrawling: func(enabled bool) error {
			if err, _ := f.switchError.Load().(error); err != nil {
				return err
			}
			f.crawling.Store(enabled)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	f.url = ts.URL
	f.client = &http.Client{
		Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return f
}

// postBody sends a POST with the given content type and returns the status
// and the body.
func (f *fixture) postBody(path, contentType, body string) (int, string) {
	f.t.Helper()
	resp, err := f.client.Post(f.url+path, contentType, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	return resp.StatusCode, string(out)
}

func hash(b byte) [20]byte {
	var h [20]byte
	for i := range h {
		h[i] = b
	}
	return h
}

// add stores a torrent with n files and returns its info hash in hex.
func (f *fixture) add(b byte, name string, n int) string {
	f.t.Helper()
	info := &metadata.Info{Name: name, Files: make([]metadata.File, n), FileCount: n}
	for i := range info.Files {
		info.Files[i] = metadata.File{Path: fmt.Sprintf("file%d.bin", i), Size: int64(i + 1)}
		info.TotalSize += int64(i + 1)
	}
	if _, err := f.store.Add(hash(b), time.Unix(int64(b), 0), info); err != nil {
		f.t.Fatal(err)
	}
	return strings.Repeat(fmt.Sprintf("%02x", b), 20)
}

func (f *fixture) get(path string) (*http.Response, string) {
	f.t.Helper()
	resp, err := f.client.Get(f.url + path)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	return resp, string(body)
}

func (f *fixture) post(path string, form url.Values) (*http.Response, string) {
	f.t.Helper()
	resp, err := f.client.PostForm(f.url+path, form)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	return resp, string(body)
}

func (f *fixture) login() {
	f.t.Helper()
	resp, _ := f.post("/login", url.Values{"password": {password}})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" {
		f.t.Fatalf("login: status %d, Location %q", resp.StatusCode, resp.Header.Get("Location"))
	}
}

type listing struct {
	Torrents []torrentJSON `json:"torrents"`
}

func (f *fixture) list(query string) []torrentJSON {
	f.t.Helper()
	resp, body := f.get("/api/torrents" + query)
	if resp.StatusCode != http.StatusOK {
		f.t.Fatalf("GET /api/torrents%s: status %d: %s", query, resp.StatusCode, body)
	}
	var l listing
	if err := json.Unmarshal([]byte(body), &l); err != nil {
		f.t.Fatalf("bad JSON %q: %v", body, err)
	}
	return l.Torrents
}

func ids(torrents []torrentJSON) []int64 {
	out := make([]int64, len(torrents))
	for i, t := range torrents {
		out[i] = t.ID
	}
	return out
}

func TestNewRejectsEmptyPassword(t *testing.T) {
	f := newFixture(t)
	_, err := New(Config{Addr: ":0", Store: f.store, Status: func() any { return nil }, SetCrawling: func(bool) error { return nil }})
	if err == nil || !strings.Contains(err.Error(), "WEB_PASSWORD") {
		t.Errorf("err = %v, want one that names WEB_PASSWORD", err)
	}
}

func TestEverythingButTheLoginFormNeedsASession(t *testing.T) {
	f := newFixture(t)
	hex := f.add(1, "secret torrent", 1)

	resp, _ := f.get("/")
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Errorf("GET /: status %d, Location %q; want a redirect to /login", resp.StatusCode, resp.Header.Get("Location"))
	}
	for _, path := range []string{"/api/torrents", "/api/torrents/" + hex, "/api/stats"} {
		resp, body := f.get(path)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("GET %s: status %d, want 401", path, resp.StatusCode)
		}
		if strings.Contains(body, "secret torrent") {
			t.Errorf("GET %s leaked data without a session", path)
		}
	}

	resp, body := f.get("/login")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `name="password"`) {
		t.Errorf("GET /login: status %d, no password field", resp.StatusCode)
	}
	if resp, _ := f.get("/static/style.css"); resp.StatusCode != http.StatusOK {
		t.Errorf("GET /static/style.css: status %d, want 200", resp.StatusCode)
	}
	for _, path := range []string{"/favicon.ico", "/static/favicon.svg"} {
		resp, body := f.get(path)
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/svg+xml" || !strings.HasPrefix(body, "<svg") {
			t.Errorf("GET %s: status %d, type %q; want the icon", path, resp.StatusCode, resp.Header.Get("Content-Type"))
		}
	}
}

func TestWrongPassword(t *testing.T) {
	f := newFixture(t)
	for _, attempt := range []string{"", "wrong", password + " ", strings.ToUpper(password)} {
		resp, body := f.post("/login", url.Values{"password": {attempt}})
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("password %q: status %d, want 401", attempt, resp.StatusCode)
		}
		if len(resp.Cookies()) != 0 {
			t.Errorf("password %q: a cookie was set", attempt)
		}
		if !strings.Contains(body, "Wrong password") {
			t.Errorf("password %q: the form does not say what went wrong", attempt)
		}
	}
	if resp, _ := f.get("/api/stats"); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("API after wrong passwords: status %d, want 401", resp.StatusCode)
	}
}

func TestLoginLogout(t *testing.T) {
	f := newFixture(t)
	resp, _ := f.post("/login", url.Values{"password": {password}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login: status %d", resp.StatusCode)
	}
	cookies := resp.Cookies()
	if len(cookies) != 1 {
		t.Fatalf("login set %d cookies, want 1", len(cookies))
	}
	c := cookies[0]
	if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || len(c.Value) != 64 || c.Secure {
		t.Errorf("session cookie: HttpOnly=%v SameSite=%v len=%d Secure=%v", c.HttpOnly, c.SameSite, len(c.Value), c.Secure)
	}

	resp, body := f.get("/")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `src="/static/app.js"`) {
		t.Errorf("GET / with a session: status %d", resp.StatusCode)
	}
	if resp, body := f.get("/api/stats"); resp.StatusCode != http.StatusOK || !strings.Contains(body, `"stored":7`) {
		t.Errorf("GET /api/stats: status %d, body %q", resp.StatusCode, body)
	}
	// With a session the login form sends you on.
	if resp, _ := f.get("/login"); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("GET /login with a session: status %d, want a redirect", resp.StatusCode)
	}

	if resp, _ := f.post("/logout", nil); resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Errorf("logout: status %d", resp.StatusCode)
	}
	if resp, _ := f.get("/api/stats"); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("API after logout: status %d, want 401", resp.StatusCode)
	}
	// The old token is dead even if a client keeps sending it.
	req, _ := http.NewRequest("GET", f.url+"/api/stats", nil)
	req.AddCookie(c)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("API with the logged-out token: %v, %v", resp, err)
	}
}

func TestSecureCookieBehindTLSProxy(t *testing.T) {
	f := newFixture(t)
	req, _ := http.NewRequest("POST", f.url+"/login", strings.NewReader(url.Values{"password": {password}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Forwarded-Proto", "https")
	resp, err := f.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if cookies := resp.Cookies(); len(cookies) != 1 || !cookies[0].Secure {
		t.Errorf("cookie behind a TLS proxy is not Secure: %v", cookies)
	}
}

func TestTooManyWrongPasswords(t *testing.T) {
	f := newFixture(t)
	for i := range maxFailures {
		if resp, _ := f.post("/login", url.Values{"password": {"guess"}}); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status %d, want 401", i+1, resp.StatusCode)
		}
	}
	// From here even the right password is refused until the window passes.
	resp, _ := f.post("/login", url.Values{"password": {password}})
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("after %d failures: status %d, want 429", maxFailures, resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Error("429 without Retry-After")
	}
	if len(resp.Cookies()) != 0 {
		t.Error("a blocked client got a session")
	}
}

func TestListings(t *testing.T) {
	f := newFixture(t)
	for i := 1; i <= 5; i++ {
		f.add(byte(i), fmt.Sprint("torrent ", i), 1)
	}
	f.login()

	all := f.list("")
	if got := fmt.Sprint(ids(all)); got != "[5 4 3 2 1]" {
		t.Errorf("latest ids = %s, want newest first", got)
	}
	first := all[0]
	if first.Name != "torrent 5" || first.InfoHash != strings.Repeat("05", 20) || first.FoundAt != "1970-01-01T00:00:05Z" {
		t.Errorf("unexpected first torrent: %+v", first)
	}

	if got := fmt.Sprint(ids(f.list("?limit=2"))); got != "[5 4]" {
		t.Errorf("limit=2 ids = %s", got)
	}
	if got := fmt.Sprint(ids(f.list("?before=4&limit=2"))); got != "[3 2]" {
		t.Errorf("before=4 ids = %s, want [3 2]", got)
	}
	// "after" comes oldest first, so a follower can append in order.
	if got := fmt.Sprint(ids(f.list("?after=2"))); got != "[3 4 5]" {
		t.Errorf("after=2 ids = %s, want [3 4 5]", got)
	}
	if got := f.list("?after=5"); len(got) != 0 {
		t.Errorf("after the newest: %d torrents, want none", len(got))
	}
	// Nothing to list is an empty array, not null: the page iterates it.
	if _, body := f.get("/api/torrents?after=5"); !strings.Contains(body, `"torrents":[]`) {
		t.Errorf("empty listing = %s", body)
	}
}

func TestListingsPreviewFilesAndTheTorrentPageHasThemAll(t *testing.T) {
	f := newFixture(t)
	hex := f.add(1, "big", 12)
	f.login()

	listed := f.list("")[0]
	if listed.FileCount != 12 || len(listed.Files) != previewFiles {
		t.Errorf("listing: file_count=%d, %d files; want 12 and %d", listed.FileCount, len(listed.Files), previewFiles)
	}
	if listed.TotalSize != 78 { // 1+2+...+12, over all files and not just the preview
		t.Errorf("total_size = %d, want 78", listed.TotalSize)
	}

	resp, body := f.get("/api/torrents/" + hex)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	var full torrentJSON
	if err := json.Unmarshal([]byte(body), &full); err != nil {
		t.Fatal(err)
	}
	if len(full.Files) != 12 || full.Files[11].Path != "file11.bin" || full.Files[11].Size != 12 {
		t.Errorf("full torrent has %d files, last %+v", len(full.Files), full.Files[len(full.Files)-1])
	}
}

// A torrent with more files than the scanner keeps is reported with its true
// count and size next to the files there are.
func TestTorrentWithMoreFilesThanAreKept(t *testing.T) {
	f := newFixture(t)
	info := &metadata.Info{
		Name:      "huge",
		Files:     []metadata.File{{Path: "a", Size: 1}, {Path: "b", Size: 2}},
		FileCount: 100_000,
		TotalSize: 1 << 50,
	}
	if _, err := f.store.Add(hash(1), time.Unix(1, 0), info); err != nil {
		t.Fatal(err)
	}
	f.login()

	listed := f.list("")[0]
	if listed.FileCount != 100_000 || listed.TotalSize != 1<<50 || len(listed.Files) != 2 {
		t.Errorf("listing: file_count=%d total_size=%d with %d files; want 100000, 2^50 and 2",
			listed.FileCount, listed.TotalSize, len(listed.Files))
	}
	_, body := f.get("/api/torrents/" + strings.Repeat("01", 20))
	var full torrentJSON
	if err := json.Unmarshal([]byte(body), &full); err != nil {
		t.Fatal(err)
	}
	if full.FileCount != 100_000 || full.TotalSize != 1<<50 || len(full.Files) != 2 {
		t.Errorf("torrent: file_count=%d total_size=%d with %d files; want 100000, 2^50 and 2",
			full.FileCount, full.TotalSize, len(full.Files))
	}
}

func TestBadRequests(t *testing.T) {
	f := newFixture(t)
	f.add(1, "x", 1)
	f.login()

	cases := map[string]int{
		"/api/torrents?limit=abc":                         http.StatusBadRequest,
		"/api/torrents?limit=0":                           http.StatusBadRequest,
		"/api/torrents?after=x":                           http.StatusBadRequest,
		"/api/torrents?before=x":                          http.StatusBadRequest,
		"/api/torrents?after=1&before=2":                  http.StatusBadRequest,
		"/api/torrents/nothex":                            http.StatusBadRequest,
		"/api/torrents/0101":                              http.StatusBadRequest,
		"/api/torrents/" + strings.Repeat("ff", 20):       http.StatusNotFound,
		"/api/torrents?limit=100000":                      http.StatusOK, // clamped
		"/api/torrents/" + strings.Repeat("01", 20):       http.StatusOK,
		"/nosuchpage":                                     http.StatusNotFound,
		"/api/torrents/" + strings.Repeat("01", 20) + "/": http.StatusNotFound,
	}
	for path, want := range cases {
		if resp, body := f.get(path); resp.StatusCode != want {
			t.Errorf("GET %s: status %d, want %d (%s)", path, resp.StatusCode, want, strings.TrimSpace(body))
		}
	}
}

func TestSecurityHeaders(t *testing.T) {
	f := newFixture(t)
	f.login()
	for _, path := range []string{"/", "/login", "/api/torrents", "/static/app.js"} {
		resp, _ := f.get(path)
		h := resp.Header
		if csp := h.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") || strings.Contains(csp, "unsafe") {
			t.Errorf("%s: Content-Security-Policy = %q", path, csp)
		}
		if h.Get("X-Content-Type-Options") != "nosniff" || h.Get("X-Frame-Options") != "DENY" {
			t.Errorf("%s: missing nosniff or frame protection", path)
		}
		if h.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: Cache-Control = %q", path, h.Get("Cache-Control"))
		}
	}
}

// Torrent and file names come from strangers. They must travel as inert data.
func TestHostileNamesStayData(t *testing.T) {
	f := newFixture(t)
	const hostile = `<script>alert(1)</script>"><img src=x onerror=alert(2)>`
	info := &metadata.Info{Name: hostile, Files: []metadata.File{{Path: hostile, Size: 1}}, FileCount: 1, TotalSize: 1}
	if _, err := f.store.Add(hash(1), time.Unix(1, 0), info); err != nil {
		t.Fatal(err)
	}
	f.login()

	resp, body := f.get("/api/torrents")
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q", ct)
	}
	// The JSON carries no raw angle brackets: they are written as escapes.
	if strings.ContainsAny(body, "<>") {
		t.Errorf("raw markup in the API response: %s", body)
	}
	if !strings.Contains(body, `\`+`u003cscript`) {
		t.Errorf("expected the name to be escaped in: %s", body)
	}
	// And it decodes back to exactly what was stored.
	if got := f.list("")[0]; got.Name != hostile || got.Files[0].Path != hostile {
		t.Errorf("name did not survive the round trip: %+v", got)
	}

	// The page itself is static: no torrent data is ever written into HTML.
	_, page := f.get("/")
	if strings.Contains(page, "alert(") {
		t.Error("the page contains torrent data")
	}
	for _, static := range []string{"/", "/login"} {
		_, html := f.get(static)
		if strings.Contains(html, "<script>") || strings.Contains(html, "onclick=") || strings.Contains(html, "<style") {
			t.Errorf("%s has inline script or style, which the CSP forbids", static)
		}
	}
	_, js := f.get("/static/app.js")
	if strings.Contains(js, "innerHTML") || strings.Contains(js, "insertAdjacentHTML") || strings.Contains(js, "document.write") {
		t.Error("app.js builds HTML from strings")
	}
}

func TestCrawlingSwitch(t *testing.T) {
	f := newFixture(t)

	// Without a session the switch does not move.
	if status, _ := f.postBody("/api/crawling", "application/json", `{"enabled":false}`); status != http.StatusUnauthorized {
		t.Errorf("without a session: status %d, want 401", status)
	}
	if !f.crawling.Load() {
		t.Fatal("crawling was switched off without a session")
	}
	f.login()

	status, body := f.postBody("/api/crawling", "application/json", `{"enabled":false}`)
	if status != http.StatusOK || !strings.Contains(body, `"crawling":false`) {
		t.Errorf("pausing: status %d, body %s", status, body)
	}
	if f.crawling.Load() {
		t.Error("the scanner was not paused")
	}
	if _, stats := f.get("/api/stats"); !strings.Contains(stats, `"crawling":false`) {
		t.Errorf("stats after pausing: %s", stats)
	}

	status, body = f.postBody("/api/crawling", "application/json; charset=utf-8", `{"enabled":true}`)
	if status != http.StatusOK || !strings.Contains(body, `"crawling":true`) {
		t.Errorf("resuming: status %d, body %s", status, body)
	}
	if !f.crawling.Load() {
		t.Error("the scanner was not resumed")
	}
}

func TestCrawlingSwitchRefusesBadRequests(t *testing.T) {
	f := newFixture(t)
	f.login()

	cases := []struct {
		contentType, body string
		want              int
	}{
		// What a form on another site could send: refused for its type.
		{"application/x-www-form-urlencoded", "enabled=false", http.StatusUnsupportedMediaType},
		{"text/plain", `{"enabled":false}`, http.StatusUnsupportedMediaType},
		{"", `{"enabled":false}`, http.StatusUnsupportedMediaType},
		{"application/json", ``, http.StatusBadRequest},
		{"application/json", `{}`, http.StatusBadRequest},
		{"application/json", `{"enabled":"no"}`, http.StatusBadRequest},
		{"application/json", `{"enabled":false,"extra":1}`, http.StatusBadRequest},
		{"application/json", `not json`, http.StatusBadRequest},
		{"application/json", `{"enabled":false,"pad":"` + strings.Repeat("x", 2000) + `"}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		if status, body := f.postBody("/api/crawling", tc.contentType, tc.body); status != tc.want {
			t.Errorf("%q %.40q: status %d, want %d (%s)", tc.contentType, tc.body, status, tc.want, strings.TrimSpace(body))
		}
	}
	if !f.crawling.Load() {
		t.Error("a refused request switched crawling off")
	}
	// The switch is not something a link or an image can trigger.
	if resp, _ := f.get("/api/crawling"); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET /api/crawling: status %d, want 405", resp.StatusCode)
	}
}

func TestCrawlingSwitchReportsAFailureToSave(t *testing.T) {
	f := newFixture(t)
	f.login()
	f.switchError.Store(errors.New("disk full"))

	status, body := f.postBody("/api/crawling", "application/json", `{"enabled":false}`)
	if status != http.StatusInternalServerError {
		t.Errorf("status %d, want 500", status)
	}
	if strings.Contains(body, "disk full") {
		t.Errorf("the internal error leaked to the client: %s", body)
	}
	if !f.crawling.Load() {
		t.Error("crawling changed although saving failed")
	}
}

// Run does not return while a request is still being answered: what the
// caller does next is close the store the request reads from.
func TestRunWaitsForRequestsInFlight(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	// A port that is free: Run does its own listening.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	entered, release := make(chan struct{}), make(chan struct{})
	srv, err := New(Config{
		Addr: addr, Password: password, Store: db,
		Status: func() any {
			close(entered)
			<-release
			return map[string]any{}
		},
		SetCrawling: func(bool) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	token, err := srv.newSession()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ran := make(chan error, 1)
	go func() { ran <- srv.Run(ctx) }()

	status := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest("GET", "http://"+addr+"/api/stats", nil)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
		// The server may not be listening yet.
		for range 100 {
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				time.Sleep(20 * time.Millisecond)
				continue
			}
			resp.Body.Close()
			status <- resp.StatusCode
			return
		}
		status <- 0
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the request never reached the server")
	}
	cancel()
	select {
	case err := <-ran:
		t.Fatalf("Run returned %v while a request was still being answered", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if err := <-ran; err != nil {
		t.Errorf("Run = %v, want nil", err)
	}
	if code := <-status; code != http.StatusOK {
		t.Errorf("the request in flight got status %d, want 200", code)
	}
}
