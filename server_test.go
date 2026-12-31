package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testUser = "tester"
	testPass = "correct-horse-battery"
)

func basicHeader(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

var basicOK = basicHeader(testUser, testPass)

func playlistBody(origin string, version int) string {
	lines := []string{
		fmt.Sprintf(`#EXTM3U x-tvg-url="%s/epg.xml.gz"`, origin),
		"",
		`#EXTINF:-1 tvg-id="1" tvg-logo="https://cdn.example.com/logo.png" group-title="4K超高清",CCTV-4K`,
		origin + "/4K%E8%B6%85%E9%AB%98%E6%B8%85/CCTV-4K%20%E8%B6%85%E9%AB%98%E6%B8%85%2850fps%29",
		`#EXTINF:-1 group-title="CCTV",CCTV-1`,
		origin + "/CCTV/CCTV-1?fcc=124.75.25.211%3A7777",
	}
	if version > 1 {
		lines = append(lines, `#EXTINF:-1 group-title="CCTV",CCTV-2`, origin+"/CCTV/CCTV-2")
	}
	lines = append(lines, "")
	return strings.Join(lines, "\n")
}

type recordedRequest struct {
	Method   string
	URI      string
	Path     string
	RawQuery string
	Host     string
	Header   http.Header
	Body     string
}

type fakeUpstream struct {
	srv      *httptest.Server
	origin   string
	mu       sync.Mutex
	requests []recordedRequest
	version  atomic.Int32
}

func newFakeUpstream(t *testing.T) *fakeUpstream {
	t.Helper()
	f := &fakeUpstream{}
	f.version.Store(1)
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	f.origin = f.srv.URL
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeUpstream) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, recordedRequest{
		Method:   r.Method,
		URI:      r.RequestURI,
		Path:     r.URL.Path,
		RawQuery: r.URL.RawQuery,
		Host:     r.Host,
		Header:   r.Header.Clone(),
		Body:     string(body),
	})
	f.mu.Unlock()

	p := r.URL.Path
	switch {
	case p == "/playlist.m3u":
		w.Header().Set("Content-Type", "audio/x-mpegurl")
		_, _ = io.WriteString(w, playlistBody(f.origin, int(f.version.Load())))
	case p == "/epg.xml.gz":
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = io.WriteString(w, "EPGDATA")
	case p == "/status":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<h1>status-page</h1>")
	case p == "/status/api/reload-config":
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	case p == "/player":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<h1>player-page</h1>")
	case p == "/redirect":
		w.Header().Set("Location", f.origin+"/status")
		w.WriteHeader(http.StatusFound)
	case p == "/setcookie":
		w.Header().Set("Set-Cookie", "r2h-token=leak; Path=/; HttpOnly")
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "ok")
	case p == "/slow":
		w.Header().Set("Content-Type", "video/mp2t")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "CHUNK1")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		time.Sleep(150 * time.Millisecond)
		_, _ = io.WriteString(w, "CHUNK2")
	case p == "/echo":
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"url": r.RequestURI, "headers": r.Header})
	case p == "/4K超高清/CCTV-4K 超高清(50fps)" || p == "/CCTV/CCTV-1" || p == "/CCTV/CCTV-2":
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = io.WriteString(w, "TS-DATA:"+r.RequestURI)
	default:
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "nope")
	}
}

func (f *fakeUpstream) lastRequest(t *testing.T) recordedRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		t.Fatal("upstream received no requests")
	}
	return f.requests[len(f.requests)-1]
}

func (f *fakeUpstream) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func (f *fakeUpstream) resetRequests() {
	f.mu.Lock()
	f.requests = nil
	f.mu.Unlock()
}

func baseEnv(upstreamOrigin string, extra map[string]string) map[string]string {
	env := map[string]string{
		"AUTH_USER":              testUser,
		"AUTH_PASSWORD":          testPass,
		"UPSTREAM_URL":           upstreamOrigin,
		"TRUST_PROXY":            "true",
		"PLAYLIST_CACHE_SECONDS": "60",
		"LOGIN_MAX_ATTEMPTS":     "5",
		"LOGIN_WINDOW_SECONDS":   "60",
		"LOGIN_LOCKOUT_SECONDS":  "60",
	}
	for k, v := range extra {
		env[k] = v
	}
	return env
}

type testGateway struct {
	cfg     *Config
	gw      *gateway
	srv     *httptest.Server
	baseURL string
	mu      sync.Mutex
	logs    []AccessLog
}

func startTestGateway(t *testing.T, upstreamOrigin string, env map[string]string, nowFn func() time.Time) *testGateway {
	t.Helper()
	cfg, err := loadConfig(baseEnv(upstreamOrigin, env))
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	tg := &testGateway{cfg: cfg}
	gw, err := newGateway(cfg, func(entry AccessLog) {
		tg.mu.Lock()
		tg.logs = append(tg.logs, entry)
		tg.mu.Unlock()
	})
	if err != nil {
		t.Fatalf("newGateway: %v", err)
	}
	if nowFn != nil {
		gw.now = nowFn
	}
	tg.gw = gw
	tg.srv = httptest.NewServer(gw)
	tg.baseURL = tg.srv.URL
	t.Cleanup(func() {
		tg.srv.Close()
		tg.gw.close()
	})
	return tg
}

func testClient() *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func mustRequest(t *testing.T, client *http.Client, method, target string, headers map[string]string, body io.Reader) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, target, body)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	return resp
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(data)
}

func formRequest(t *testing.T, client *http.Client, target string, values url.Values, headers map[string]string) *http.Response {
	t.Helper()
	if headers == nil {
		headers = map[string]string{}
	}
	headers["Content-Type"] = "application/x-www-form-urlencoded"
	return mustRequest(t, client, http.MethodPost, target, headers, strings.NewReader(values.Encode()))
}

func findCookie(resp *http.Response, name string) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func loginCookie(t *testing.T, client *http.Client, baseURL, next string) string {
	t.Helper()
	resp := formRequest(t, client, baseURL+"/login", url.Values{
		"username": {testUser},
		"password": {testPass},
		"next":     {next},
	}, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login status = %d, want 303", resp.StatusCode)
	}
	c := findCookie(resp, "iptv_session")
	if c == nil {
		t.Fatal("session cookie must be set")
	}
	return c.Name + "=" + c.Value
}

/* ------------------------------------------------------------------ */
/* playlist helpers                                                    */
/* ------------------------------------------------------------------ */

func TestPlaylistHelpersPreserveUnrelatedQueryParameters(t *testing.T) {
	if got := stripQueryParam("a=1&gw_token=secret&b=%E4%B8%AD", "gw_token"); got != "a=1&b=%E4%B8%AD" {
		t.Fatalf("stripQueryParam = %q", got)
	}
	if got := stripQueryParam("gw_token=x", "gw_token"); got != "" {
		t.Fatalf("stripQueryParam all = %q", got)
	}
	if got := stripQueryParamFromURL("https://h/p?r2h-token=x&a=1#frag", "r2h-token"); got != "https://h/p?a=1#frag" {
		t.Fatalf("stripQueryParamFromURL = %q", got)
	}
	if got := addTokenParam("https://h/p?fcc=1%3A2", "tok", "gw_token"); got != "https://h/p?fcc=1%3A2&gw_token=tok" {
		t.Fatalf("addTokenParam = %q", got)
	}
	if got := addTokenParam("https://h/p?gw_token=old&x=1", "tok", "gw_token"); got != "https://h/p?x=1&gw_token=tok" {
		t.Fatalf("addTokenParam replace = %q", got)
	}
}

func TestTransformPlaylistRewritesURLsAndInternalAttributesOnly(t *testing.T) {
	raw := strings.Join([]string{
		`#EXTM3U x-tvg-url="http://192.168.1.10:5140/epg.xml.gz"`,
		`#EXTINF:-1 tvg-logo="https://cdn.example.com/a.png" catchup-source="http://192.168.1.10:5140/rtsp/1.2.3.4:554/ch?playseek={utc}"`,
		`http://192.168.1.10:5140/CCTV/CCTV-1?fcc=1.2.3.4%3A7777`,
		`Group/Relative%20Channel`,
		`/Root/Channel`,
		`rtsp://1.2.3.4:554/live`,
	}, "\n")
	out := transformPlaylist(raw, PlaylistOptions{
		PublicOrigin:   "https://iptv.example.com",
		UpstreamOrigin: "http://192.168.1.10:5140",
		UpstreamHosts: map[string]bool{
			"192.168.1.10:5140": true,
			"192.168.1.10":      true,
		},
		PublicHost: "iptv.example.com",
		Token:      "TOK",
		TokenParam: "gw_token",
	})
	lines := strings.Split(out, "\n")
	want := []string{
		`#EXTM3U x-tvg-url="https://iptv.example.com/epg.xml.gz?gw_token=TOK"`,
		`#EXTINF:-1 tvg-logo="https://cdn.example.com/a.png" catchup-source="https://iptv.example.com/rtsp/1.2.3.4:554/ch?playseek={utc}&gw_token=TOK"`,
		`https://iptv.example.com/CCTV/CCTV-1?fcc=1.2.3.4%3A7777&gw_token=TOK`,
		`https://iptv.example.com/Group/Relative%20Channel?gw_token=TOK`,
		`https://iptv.example.com/Root/Channel?gw_token=TOK`,
		`rtsp://1.2.3.4:554/live`,
	}
	for i, w := range want {
		if lines[i] != w {
			t.Errorf("line %d = %q, want %q", i, lines[i], w)
		}
	}
}

func TestParsePlaylistInfoExtractsChannelAndEPGPaths(t *testing.T) {
	paths := parsePlaylistInfo(playlistBody("http://192.168.1.10:5140", 1))
	for _, p := range []string{
		"/CCTV/CCTV-1",
		"/epg.xml.gz",
		"/4K%E8%B6%85%E9%AB%98%E6%B8%85/CCTV-4K%20%E8%B6%85%E9%AB%98%E6%B8%85%2850fps%29",
	} {
		if _, ok := paths[p]; !ok {
			t.Errorf("missing path %q", p)
		}
	}
	if _, ok := paths["/CCTV/CCTV-2"]; ok {
		t.Errorf("unexpected path /CCTV/CCTV-2")
	}
}

/* ------------------------------------------------------------------ */
/* authentication behaviour                                            */
/* ------------------------------------------------------------------ */

func TestUnauthenticatedRequests(t *testing.T) {
	up := newFakeUpstream(t)
	tg := startTestGateway(t, up.origin, nil, nil)
	client := testClient()

	resp := mustRequest(t, client, http.MethodGet, tg.baseURL+"/status", map[string]string{"Accept": "text/html,application/xhtml+xml"}, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/login?next=%2Fstatus" {
		t.Fatalf("browser: status=%d location=%q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if up.requestCount() != 0 {
		t.Fatalf("must not touch upstream before auth")
	}

	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/status", map[string]string{"Accept": "application/json"}, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("api status = %d, want 401", resp.StatusCode)
	}
	if !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), `Basic realm="rtp2httpd"`) {
		t.Fatalf("www-authenticate = %q", resp.Header.Get("WWW-Authenticate"))
	}
	if up.requestCount() != 0 {
		t.Fatalf("must not touch upstream before auth")
	}

	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/", map[string]string{"Accept": "text/html"}, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/login?next=%2Fplayer" {
		t.Fatalf("root: status=%d location=%q", resp.StatusCode, resp.Header.Get("Location"))
	}

	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/CCTV/CCTV-1?gw_token=wrong", nil, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token status = %d, want 401", resp.StatusCode)
	}
	if up.requestCount() != 0 {
		t.Fatalf("must not touch upstream before auth")
	}
}

func TestLoginPageAndSessionCookie(t *testing.T) {
	up := newFakeUpstream(t)
	tg := startTestGateway(t, up.origin, nil, nil)
	client := testClient()

	resp := mustRequest(t, client, http.MethodGet, tg.baseURL+"/login", map[string]string{"Accept": "text/html"}, nil)
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login page status = %d", resp.StatusCode)
	}
	if !strings.Contains(body, `<form method="post" action="/login"`) {
		t.Fatalf("login page missing form")
	}
	if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Errorf("CSP = %q", resp.Header.Get("Content-Security-Policy"))
	}
	if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("X-Frame-Options") != "DENY" {
		t.Errorf("hardening headers missing: %v", resp.Header)
	}

	resp = formRequest(t, client, tg.baseURL+"/login", url.Values{
		"username": {testUser},
		"password": {testPass},
		"next":     {"/status"},
	}, map[string]string{"X-Forwarded-Proto": "https"})
	body = readBody(t, resp)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/status" {
		t.Fatalf("login: status=%d location=%q body=%s", resp.StatusCode, resp.Header.Get("Location"), body)
	}
	setCookie := strings.Join(resp.Header.Values("Set-Cookie"), "\n")
	for _, want := range []string{"HttpOnly", "SameSite=Lax", "Secure", "Max-Age=604800"} {
		if !strings.Contains(setCookie, want) {
			t.Errorf("Set-Cookie %q missing %q", setCookie, want)
		}
	}
	cookie := findCookie(resp, "iptv_session")
	if cookie == nil {
		t.Fatal("session cookie must be set")
	}
	pair := cookie.Name + "=" + cookie.Value

	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/status", map[string]string{"Cookie": pair, "X-Forwarded-Proto": "https"}, nil)
	body = readBody(t, resp)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "status-page") {
		t.Fatalf("status with cookie: status=%d body=%s", resp.StatusCode, body)
	}

	// Session cookie works for POST APIs (status page actions) too.
	resp = mustRequest(t, client, http.MethodPost, tg.baseURL+"/status/api/reload-config", map[string]string{"Cookie": pair}, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST status api = %d, want 200", resp.StatusCode)
	}
	last := up.lastRequest(t)
	if last.Method != http.MethodPost || last.Path != "/status/api/reload-config" {
		t.Fatalf("upstream got %s %s", last.Method, last.Path)
	}

	// Logged-in visit to /login redirects onward.
	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/login?next=%2Fplayer", map[string]string{"Cookie": pair}, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/player" {
		t.Fatalf("login while logged in: status=%d location=%q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Logout clears the cookie.
	resp = mustRequest(t, client, http.MethodPost, tg.baseURL+"/logout", map[string]string{"Cookie": pair}, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("logout status = %d", resp.StatusCode)
	}
	if sc := strings.Join(resp.Header.Values("Set-Cookie"), "\n"); !strings.Contains(sc, "Max-Age=0") {
		t.Fatalf("logout Set-Cookie = %q", sc)
	}
}

func TestWrongPasswordAndBruteForceRateLimit(t *testing.T) {
	up := newFakeUpstream(t)
	tg := startTestGateway(t, up.origin, map[string]string{
		"LOGIN_MAX_ATTEMPTS":    "3",
		"LOGIN_LOCKOUT_SECONDS": "60",
	}, nil)
	client := testClient()

	for i := 0; i < 3; i++ {
		resp := mustRequest(t, client, http.MethodGet, tg.baseURL+"/status", map[string]string{
			"Authorization": basicHeader(testUser, "wrong-password"),
		}, nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status=%d, want 401", i, resp.StatusCode)
		}
	}
	resp := mustRequest(t, client, http.MethodGet, tg.baseURL+"/status", map[string]string{"Authorization": basicOK}, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("locked status = %d, want 429", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") != "60" {
		t.Errorf("Retry-After = %q, want 60", resp.Header.Get("Retry-After"))
	}

	resp = formRequest(t, client, tg.baseURL+"/login", url.Values{
		"username": {testUser},
		"password": {testPass},
	}, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("locked login POST = %d, want 429", resp.StatusCode)
	}
	if len(resp.Cookies()) != 0 {
		t.Errorf("locked login must not set cookie")
	}

	// A different client IP (right-most X-Forwarded-For entry) is unaffected.
	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/status", map[string]string{
		"Authorization":   basicOK,
		"X-Forwarded-For": "198.51.100.7",
	}, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("other ip status = %d, want 200", resp.StatusCode)
	}
}

func TestSessionExpiryTamperingAndRedirects(t *testing.T) {
	up := newFakeUpstream(t)
	var clock time.Time
	nowFn := func() time.Time {
		if clock.IsZero() {
			return time.Now()
		}
		return clock
	}
	tg := startTestGateway(t, up.origin, map[string]string{"SESSION_TTL_SECONDS": "60"}, nowFn)
	client := testClient()

	cookiePair := loginCookie(t, client, tg.baseURL, "/status")
	resp := mustRequest(t, client, http.MethodGet, tg.baseURL+"/status", map[string]string{"Cookie": cookiePair}, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("session status = %d, want 200", resp.StatusCode)
	}

	// Tampered signature is rejected.
	tampered := cookiePair[:len(cookiePair)-2] + "xx"
	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/status", map[string]string{
		"Cookie": tampered,
		"Accept": "application/json",
	}, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("tampered status = %d, want 401", resp.StatusCode)
	}

	// Expired session is rejected.
	clock = time.Now().Add(61 * time.Second)
	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/status", map[string]string{
		"Cookie": cookiePair,
		"Accept": "application/json",
	}, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expired status = %d, want 401", resp.StatusCode)
	}
	if cd := resp.Header.Get("Set-Cookie"); cd != "" {
		t.Logf("expired response set-cookie: %s", cd)
	}

	// Non-local next targets fall back to /player.
	clock = time.Time{}
	for _, next := range []string{"https://evil.example/x", "//evil.example", `/\evil.example`, "/login"} {
		resp := formRequest(t, client, tg.baseURL+"/login", url.Values{
			"username": {testUser},
			"password": {testPass},
			"next":     {next},
		}, nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/player" {
			t.Errorf("next=%q: status=%d location=%q", next, resp.StatusCode, resp.Header.Get("Location"))
		}
	}
}

func TestBasicAuthProxySanitisation(t *testing.T) {
	up := newFakeUpstream(t)
	tg := startTestGateway(t, up.origin, map[string]string{"UPSTREAM_TOKEN": "upstream-secret-123"}, nil)
	client := testClient()

	resp := mustRequest(t, client, http.MethodGet, tg.baseURL+"/status", map[string]string{
		"Authorization":     basicOK,
		"Cookie":            "client_cookie=should-not-leak; r2h-token=client-supplied",
		"X-Forwarded-For":   "1.1.1.1, 203.0.113.50",
		"X-Forwarded-Host":  "iptv.example.com",
		"X-Forwarded-Proto": "https",
		"X-Real-IP":         "1.1.1.1",
		"X-Custom-Test":     "yes",
	}, nil)
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "status-page") {
		t.Fatalf("status: %d %s", resp.StatusCode, body)
	}
	upReq := up.lastRequest(t)
	if got := upReq.Header.Get("Authorization"); got != "" {
		t.Errorf("Authorization leaked: %q", got)
	}
	if got := upReq.Header.Get("Cookie"); got != "r2h-token=upstream-secret-123" {
		t.Errorf("Cookie = %q", got)
	}
	upHost, _ := url.Parse(up.origin)
	if upReq.Host != upHost.Host {
		t.Errorf("Host = %q, want %q", upReq.Host, upHost.Host)
	}
	checks := map[string]string{
		"X-Forwarded-For":   "203.0.113.50",
		"X-Real-IP":         "203.0.113.50",
		"X-Forwarded-Host":  "iptv.example.com",
		"X-Forwarded-Proto": "https",
		"X-Custom-Test":     "yes",
		"Accept-Encoding":   "identity",
	}
	for h, want := range checks {
		if got := upReq.Header.Get(h); got != want {
			t.Errorf("%s = %q, want %q", h, got, want)
		}
	}

	// Root redirects to the built-in player once authenticated.
	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/", map[string]string{"Authorization": basicOK}, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/player" {
		t.Errorf("root redirect: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Upstream redirects pointing at the internal origin are rewritten to the public origin.
	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/redirect", map[string]string{
		"Authorization":     basicOK,
		"X-Forwarded-Host":  "iptv.example.com",
		"X-Forwarded-Proto": "https",
	}, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "https://iptv.example.com/status" {
		t.Errorf("redirect rewrite: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Upstream Set-Cookie must never reach clients.
	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/setcookie", map[string]string{"Authorization": basicOK}, nil)
	resp.Body.Close()
	if len(resp.Header.Values("Set-Cookie")) != 0 {
		t.Errorf("client received upstream Set-Cookie: %v", resp.Header.Values("Set-Cookie"))
	}

	// Upstream 404 passes through.
	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/missing", map[string]string{"Authorization": basicOK}, nil)
	body = readBody(t, resp)
	if resp.StatusCode != http.StatusNotFound || body != "nope" {
		t.Errorf("404 passthrough: %d %q", resp.StatusCode, body)
	}

	// Our token query param is stripped before forwarding, other params stay verbatim.
	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/echo?a=1&gw_token=whatever&b=%E4%B8%AD", map[string]string{"Authorization": basicOK}, nil)
	body = readBody(t, resp)
	var echo struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal([]byte(body), &echo); err != nil {
		t.Fatalf("echo json: %v (%s)", err, body)
	}
	if echo.URL != "/echo?a=1&b=%E4%B8%AD" {
		t.Errorf("echo url = %q", echo.URL)
	}
}

func TestPlaylistRewritingAndTokenPlayback(t *testing.T) {
	up := newFakeUpstream(t)
	tg := startTestGateway(t, up.origin, map[string]string{"UPSTREAM_TOKEN": "upstream-secret-123"}, nil)
	client := testClient()

	resp := mustRequest(t, client, http.MethodGet, tg.baseURL+"/playlist.m3u", map[string]string{
		"Authorization":     basicOK,
		"X-Forwarded-Host":  "iptv.example.com",
		"X-Forwarded-Proto": "https",
	}, nil)
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("playlist status = %d body=%s", resp.StatusCode, body)
	}
	if resp.Header.Get("Cache-Control") != "no-store" || !strings.Contains(resp.Header.Get("Content-Type"), "audio/x-mpegurl") {
		t.Errorf("playlist headers: %v", resp.Header)
	}
	if strings.Contains(body, up.origin) {
		t.Errorf("internal upstream origin leaked into playlist")
	}
	if !strings.Contains(body, `tvg-logo="https://cdn.example.com/logo.png"`) {
		t.Errorf("external tvg-logo was modified")
	}
	var urlLines []string
	for _, line := range strings.Split(body, "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			urlLines = append(urlLines, line)
		}
	}
	if len(urlLines) != 2 {
		t.Fatalf("url lines = %d, want 2", len(urlLines))
	}
	for _, line := range urlLines {
		if !strings.HasPrefix(line, "https://iptv.example.com/") {
			t.Errorf("url not rewritten: %q", line)
		}
	}
	if !strings.Contains(urlLines[1], "/CCTV/CCTV-1?fcc=124.75.25.211%3A7777&gw_token=") {
		t.Errorf("fcc url = %q", urlLines[1])
	}

	upReq := up.lastRequest(t)
	if upReq.Path != "/playlist.m3u" {
		t.Errorf("upstream playlist path = %q", upReq.Path)
	}
	if got := upReq.Header.Get("Cookie"); got != "r2h-token=upstream-secret-123" {
		t.Errorf("playlist cookie = %q", got)
	}
	if got := upReq.Header.Get("Authorization"); got != "" {
		t.Errorf("authorization leaked to upstream: %q", got)
	}

	// Token from the playlist matches the derived token and can play the stream.
	parsed, err := url.Parse(urlLines[1])
	if err != nil {
		t.Fatalf("parse playlist url: %v", err)
	}
	token := parsed.Query().Get("gw_token")
	if token != tg.cfg.PlaybackToken {
		t.Errorf("token = %q, want %q", token, tg.cfg.PlaybackToken)
	}
	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/CCTV/CCTV-1?fcc=124.75.25.211%3A7777&gw_token="+token, nil, nil)
	body = readBody(t, resp)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "video/mp2t" {
		t.Fatalf("stream: %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if body != "TS-DATA:/CCTV/CCTV-1?fcc=124.75.25.211%3A7777" {
		t.Errorf("stream body = %q", body)
	}
	upStream := up.lastRequest(t)
	if upStream.URI != "/CCTV/CCTV-1?fcc=124.75.25.211%3A7777" {
		t.Errorf("upstream stream uri = %q", upStream.URI)
	}
	if got := upStream.Header.Get("Cookie"); got != "r2h-token=upstream-secret-123" {
		t.Errorf("stream cookie = %q", got)
	}
	if got := upStream.Header.Get("Accept-Encoding"); got != "identity" {
		t.Errorf("stream accept-encoding = %q", got)
	}

	// Chinese percent-encoded channels work too.
	cnPath := "/4K%E8%B6%85%E9%AB%98%E6%B8%85/CCTV-4K%20%E8%B6%85%E9%AB%98%E6%B8%85%2850fps%29"
	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+cnPath+"?gw_token="+token, nil, nil)
	body = readBody(t, resp)
	if resp.StatusCode != http.StatusOK || body != "TS-DATA:"+cnPath {
		t.Errorf("cn channel: %d %q", resp.StatusCode, body)
	}

	// EPG URL from the playlist is allowed with the token.
	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/epg.xml.gz?gw_token="+token, nil, nil)
	body = readBody(t, resp)
	if resp.StatusCode != http.StatusOK || body != "EPGDATA" {
		t.Errorf("epg: %d %q", resp.StatusCode, body)
	}

	// Token can fetch the playlist itself.
	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/playlist.m3u?gw_token="+token, nil, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("playlist via token = %d", resp.StatusCode)
	}
}

func TestPlaybackTokenLeastPrivilege(t *testing.T) {
	up := newFakeUpstream(t)
	tg := startTestGateway(t, up.origin, nil, nil)
	client := testClient()
	token := tg.cfg.PlaybackToken

	for _, path := range []string{"/status?gw_token=" + token, "/player?gw_token=" + token, "/CCTV/CCTV-2?gw_token=" + token} {
		resp := mustRequest(t, client, http.MethodGet, tg.baseURL+path, nil, nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: status = %d, want 403", path, resp.StatusCode)
		}
	}

	resp := mustRequest(t, client, http.MethodPost, tg.baseURL+"/status/api/reload-config", map[string]string{"Content-Type": "application/json"}, strings.NewReader("{}"))
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("POST without auth = %d, want 401", resp.StatusCode)
	}
	resp = mustRequest(t, client, http.MethodPost, tg.baseURL+"/status/api/reload-config?gw_token="+token, nil, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("POST with token = %d, want 403", resp.StatusCode)
	}

	up.mu.Lock()
	nonPlaylist := 0
	for _, r := range up.requests {
		if r.Path != "/playlist.m3u" {
			nonPlaylist++
		}
	}
	up.mu.Unlock()
	if nonPlaylist != 0 {
		t.Errorf("upstream received %d non-playlist requests", nonPlaylist)
	}

	// Invalid token is 401, never 403.
	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/CCTV/CCTV-1?gw_token="+token+"x", nil, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("invalid token status = %d, want 401", resp.StatusCode)
	}
}

func TestPasswordChangeRotatesSecrets(t *testing.T) {
	up := newFakeUpstream(t)
	tg := startTestGateway(t, up.origin, nil, nil)
	otherCfg, err := loadConfig(baseEnv(up.origin, map[string]string{"AUTH_PASSWORD": "another-strong-password"}))
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if otherCfg.PlaybackToken == tg.cfg.PlaybackToken {
		t.Errorf("playback token did not change")
	}
	if string(otherCfg.SessionKey) == string(tg.cfg.SessionKey) {
		t.Errorf("session key did not change")
	}
}

func TestAllowedPathsFollowPlaylistUpdates(t *testing.T) {
	up := newFakeUpstream(t)
	tg := startTestGateway(t, up.origin, nil, nil)
	client := testClient()
	token := tg.cfg.PlaybackToken

	resp := mustRequest(t, client, http.MethodGet, tg.baseURL+"/CCTV/CCTV-2?gw_token="+token, nil, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unknown channel status = %d, want 403", resp.StatusCode)
	}

	up.version.Store(2)
	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/CCTV/CCTV-2?gw_token="+token, nil, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cached allow-list should still forbid: %d", resp.StatusCode)
	}

	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/playlist.m3u", map[string]string{"Authorization": basicOK}, nil)
	body := readBody(t, resp)
	if !strings.Contains(body, "CCTV-2") {
		t.Fatalf("playlist did not include CCTV-2")
	}
	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/CCTV/CCTV-2?gw_token="+token, nil, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("refreshed channel status = %d, want 200", resp.StatusCode)
	}
}

func TestAllowedPathsExpireAfterTTL(t *testing.T) {
	up := newFakeUpstream(t)
	tg := startTestGateway(t, up.origin, map[string]string{"PLAYLIST_CACHE_SECONDS": "0.05"}, nil)
	client := testClient()
	token := tg.cfg.PlaybackToken

	resp := mustRequest(t, client, http.MethodGet, tg.baseURL+"/CCTV/CCTV-1?gw_token="+token, nil, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initial channel status = %d", resp.StatusCode)
	}
	up.version.Store(2)
	time.Sleep(90 * time.Millisecond)
	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/CCTV/CCTV-2?gw_token="+token, nil, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expired cache status = %d, want 200", resp.StatusCode)
	}
}

func TestUnavailableUpstream(t *testing.T) {
	up := newFakeUpstream(t)
	tg := startTestGateway(t, up.origin, map[string]string{"PLAYLIST_CACHE_SECONDS": "0"}, nil)
	client := testClient()
	token := tg.cfg.PlaybackToken

	up.srv.Close()

	resp := mustRequest(t, client, http.MethodGet, tg.baseURL+"/playlist.m3u", map[string]string{"Authorization": basicOK}, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("playlist status = %d, want 502", resp.StatusCode)
	}
	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/CCTV/CCTV-1?gw_token="+token, nil, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("token stream status = %d, want 503", resp.StatusCode)
	}
	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/status", map[string]string{"Authorization": basicOK}, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("admin status = %d, want 502", resp.StatusCode)
	}
}

/* ------------------------------------------------------------------ */
/* streaming behaviour                                                 */
/* ------------------------------------------------------------------ */

func TestStreamsForwardedWithoutBuffering(t *testing.T) {
	up := newFakeUpstream(t)
	tg := startTestGateway(t, up.origin, nil, nil)
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			DisableCompression: true,
			Proxy:              nil,
		},
	}
	defer client.CloseIdleConnections()

	started := time.Now()
	req, err := http.NewRequest(http.MethodGet, tg.baseURL+"/slow", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", basicOK)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("slow request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("slow status = %d", resp.StatusCode)
	}
	first := make([]byte, 6)
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatalf("read first chunk: %v", err)
	}
	if string(first) != "CHUNK1" {
		t.Fatalf("first chunk = %q", first)
	}
	if elapsed := time.Since(started); elapsed >= 120*time.Millisecond {
		t.Errorf("first chunk took %v, stream is probably buffered", elapsed)
	}
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read rest: %v", err)
	}
	if string(rest) != "CHUNK2" {
		t.Errorf("second chunk = %q", rest)
	}
}

func TestAccessLogsNeverContainQueryStrings(t *testing.T) {
	up := newFakeUpstream(t)
	tg := startTestGateway(t, up.origin, nil, nil)
	client := testClient()
	token := tg.cfg.PlaybackToken

	resp := mustRequest(t, client, http.MethodGet, tg.baseURL+"/CCTV/CCTV-1?gw_token="+token, nil, nil)
	resp.Body.Close()
	resp = mustRequest(t, client, http.MethodGet, tg.baseURL+"/login?next=%2Fstatus", nil, nil)
	resp.Body.Close()
	time.Sleep(20 * time.Millisecond)

	tg.mu.Lock()
	logs := append([]AccessLog(nil), tg.logs...)
	tg.mu.Unlock()
	if len(logs) < 2 {
		t.Fatalf("expected at least 2 log entries, got %d", len(logs))
	}
	raw, _ := json.Marshal(logs)
	if strings.Contains(string(raw), token) {
		t.Errorf("playback token leaked into logs")
	}
	if strings.Contains(string(raw), "gw_token") {
		t.Errorf("query string leaked into logs")
	}
	found := false
	for _, l := range logs {
		if l.Event == "access" && l.Path == "/CCTV/CCTV-1" {
			found = true
			if l.Auth != "token" {
				t.Errorf("auth = %q, want token", l.Auth)
			}
			if l.Scope == nil || *l.Scope != "playback" {
				t.Errorf("scope = %v, want playback", l.Scope)
			}
			if l.Status != 200 {
				t.Errorf("status = %d, want 200", l.Status)
			}
		}
	}
	if !found {
		t.Errorf("no access log entry for /CCTV/CCTV-1")
	}
}
