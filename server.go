package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	playlistPath       = "/playlist.m3u"
	maxPlaylistBytes   = 4 * 1024 * 1024
	maxLoginBodyBytes  = 16 * 1024
	requestBodyBufSize = 32 * 1024
)

var hopByHopHeaders = map[string]bool{
	"connection":          true,
	"keep-alive":          true,
	"proxy-authenticate":  true,
	"proxy-authorization": true,
	"te":                  true,
	"trailer":             true,
	"transfer-encoding":   true,
	"upgrade":             true,
}

var reHost = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9.\-:\[\]]*[A-Za-z0-9\]])?$`)

func isValidHost(host string) bool {
	return host != "" && len(host) <= 255 && reHost.MatchString(host)
}

func normalizeIP(ip string) string {
	out := strings.TrimSpace(ip)
	return strings.TrimPrefix(out, "::ffff:")
}

// AccessLog is one JSON line emitted for every handled request.
type AccessLog struct {
	Time   string  `json:"time"`
	Event  string  `json:"event"`
	IP     string  `json:"ip"`
	Method string  `json:"method"`
	Path   string  `json:"path"`
	Status int     `json:"status"`
	Bytes  int64   `json:"bytes"`
	MS     int64   `json:"ms"`
	Auth   string  `json:"auth"`
	Scope  *string `json:"scope"`
}

type loginPageData struct {
	Username string
	Next     string
	Version  string
	Message  template.HTML
	Locked   bool
}

const loginPageHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="no-referrer">
<meta name="robots" content="noindex, nofollow">
<title>IPTV 登录</title>
<style>
:root { color-scheme: dark light; --bg:#0f1216; --card:#171c23; --text:#e8edf4; --sub:#9aa7b8; --line:#2a323d; --accent:#3b82f6; --err:#ff6b6b; --input:#0d1117; }
@media (prefers-color-scheme: light) { :root { --bg:#f2f5f9; --card:#ffffff; --text:#1a2230; --sub:#5c6b80; --line:#d7dee9; --accent:#2563eb; --err:#c0392b; --input:#f7f9fc; } }
* { box-sizing: border-box; }
body { margin:0; min-height:100vh; display:flex; align-items:center; justify-content:center; padding:24px; background:var(--bg); color:var(--text); font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif; }
.card { width:100%; max-width:360px; background:var(--card); border:1px solid var(--line); border-radius:14px; padding:28px 24px 22px; box-shadow:0 12px 40px rgba(0,0,0,.18); }
h1 { margin:0 0 6px; font-size:20px; font-weight:650; letter-spacing:.2px; }
.sub { margin:0 0 18px; color:var(--sub); font-size:13px; line-height:1.6; }
.msg { margin:0 0 14px; padding:9px 11px; border-radius:8px; font-size:13px; line-height:1.5; color:var(--err); background:color-mix(in srgb, var(--err) 12%, transparent); border:1px solid color-mix(in srgb, var(--err) 35%, transparent); }
label { display:block; margin:12px 0 6px; font-size:13px; color:var(--sub); }
input { width:100%; height:40px; padding:0 12px; border-radius:9px; border:1px solid var(--line); background:var(--input); color:var(--text); font-size:15px; outline:none; }
input:focus { border-color:var(--accent); box-shadow:0 0 0 3px color-mix(in srgb, var(--accent) 25%, transparent); }
button { width:100%; height:42px; margin-top:20px; border:0; border-radius:9px; background:var(--accent); color:#fff; font-size:15px; font-weight:600; cursor:pointer; }
button:hover { filter:brightness(1.08); }
button:disabled { opacity:.6; cursor:not-allowed; }
.foot { margin-top:14px; color:var(--sub); font-size:12px; text-align:center; opacity:.8; }
</style>
</head>
<body>
<main class="card">
<h1>IPTV 直播入口</h1>
{{.Message}}
<form method="post" action="/login" autocomplete="on">
<input type="hidden" name="next" value="{{.Next}}">
<label for="username">用户名</label>
<input id="username" name="username" type="text" value="{{.Username}}" autocomplete="username" autocapitalize="none" spellcheck="false" required{{if eq .Username ""}} autofocus{{end}}>
<label for="password">密码</label>
<input id="password" name="password" type="password" autocomplete="current-password" required{{if ne .Username ""}} autofocus{{end}}>
<button type="submit"{{if .Locked}} disabled{{end}}>登录</button>
</form>
<p class="foot">rtp2httpd-auth-gateway v{{.Version}}</p>
</main>
</body>
</html>
`

var loginTemplate = template.Must(template.New("login").Parse(loginPageHTML))

func renderLoginPage(username, next, errText string, locked bool, retryAfter int) string {
	var message template.HTML
	if errText != "" {
		msg := html.EscapeString(errText)
		if locked && retryAfter > 0 {
			msg += fmt.Sprintf("（约 %d 秒后可重试）", retryAfter)
		}
		message = template.HTML(`<p class="msg" role="alert">` + msg + `</p>`)
	} else {
		message = `<p class="sub">请输入访问凭据，验证后可观看直播与使用播放器。</p>`
	}
	var buf bytes.Buffer
	_ = loginTemplate.Execute(&buf, loginPageData{
		Username: username,
		Next:     next,
		Version:  Version,
		Message:  message,
		Locked:   locked,
	})
	return buf.String()
}

func safeNext(next, fallback string) string {
	if next == "" || len(next) > 2048 {
		return fallback
	}
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, `/\`) {
		return fallback
	}
	if strings.ContainsAny(next, "\r\n\\") {
		return fallback
	}
	if next == "/login" || strings.HasPrefix(next, "/login?") || next == "/logout" {
		return fallback
	}
	return next
}

func joinPath(base, path string) string {
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if base == "" {
		return path
	}
	return strings.TrimRight(base, "/") + path
}

type playlistCacheEntry struct {
	at    time.Time
	paths map[string]struct{}
}

type playlistFlight struct {
	done      chan struct{}
	paths     map[string]struct{}
	available bool
}

type gateway struct {
	cfg  *Config
	log  func(AccessLog)
	now  func() time.Time
	lim  *rateLimiter
	http *http.Client

	upstreamBasePath string
	upstreamScheme   string
	upstreamBaseURL  *url.URL
	upstreamHosts    map[string]bool

	logMu sync.Mutex

	cacheMu  sync.Mutex
	cache    *playlistCacheEntry
	inflight *playlistFlight
}

func newGateway(cfg *Config, logFn func(AccessLog)) (*gateway, error) {
	base, err := url.Parse(cfg.UpstreamURL)
	if err != nil {
		return nil, errors.New("invalid UPSTREAM_URL")
	}
	basePath := strings.TrimRight(base.EscapedPath(), "/")
	if basePath == "/" {
		basePath = ""
	}
	hostname := strings.ToLower(base.Hostname())
	port := base.Port()
	if port == "" {
		if base.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	upstreamHosts := map[string]bool{
		strings.ToLower(base.Host): true,
		hostname:                   true,
		"localhost:" + port:        true,
		"127.0.0.1:" + port:        true,
	}

	transport := &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:        600,
		MaxIdleConnsPerHost: 512,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  true,
		ForceAttemptHTTP2:   false,
	}
	g := &gateway{
		cfg: cfg,
		log: logFn,
		now: time.Now,
		lim: newRateLimiter(cfg.LoginMaxAttempts, cfg.LoginWindow, cfg.LoginLockout, 4096),
		http: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		upstreamBasePath: basePath,
		upstreamScheme:   base.Scheme,
		upstreamBaseURL:  base,
		upstreamHosts:    upstreamHosts,
	}
	if g.log == nil {
		g.log = defaultAccessLogger()
	}
	return g, nil
}

func (g *gateway) close() {
	if tr, ok := g.http.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
}

func defaultAccessLogger() func(AccessLog) {
	var mu sync.Mutex
	return func(entry AccessLog) {
		data, err := json.Marshal(entry)
		if err != nil {
			return
		}
		mu.Lock()
		fmt.Println(string(data))
		mu.Unlock()
	}
}

func (g *gateway) clientIP(r *http.Request) string {
	if g.cfg.TrustProxy {
		raw := strings.Join(r.Header.Values("X-Forwarded-For"), ",")
		parts := strings.Split(raw, ",")
		for i := len(parts) - 1; i >= 0; i-- {
			if p := normalizeIP(parts[i]); p != "" {
				return p
			}
		}
	}
	addr := r.RemoteAddr
	if host, _, err := net.SplitHostPort(addr); err == nil {
		addr = host
	}
	return normalizeIP(addr)
}

func firstCommaValue(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return strings.TrimSpace(strings.Split(values[0], ",")[0])
}

func (g *gateway) effectiveProto(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	if g.cfg.TrustProxy {
		xfp := strings.ToLower(firstCommaValue(r.Header.Values("X-Forwarded-Proto")))
		if xfp == "https" || xfp == "http" {
			return xfp
		}
	}
	return "http"
}

func (g *gateway) publicHostOf(r *http.Request) string {
	host := ""
	if g.cfg.TrustProxy {
		host = firstCommaValue(r.Header.Values("X-Forwarded-Host"))
	}
	if host == "" {
		host = strings.TrimSpace(r.Host)
	}
	if isValidHost(host) {
		return host
	}
	if g.cfg.PublicBaseURL != "" {
		if u, err := url.Parse(g.cfg.PublicBaseURL); err == nil {
			return u.Host
		}
	}
	return g.cfg.UpstreamHost
}

func (g *gateway) publicOriginOf(r *http.Request) string {
	if g.cfg.PublicBaseURL != "" {
		return g.cfg.PublicBaseURL
	}
	return g.effectiveProto(r) + "://" + g.publicHostOf(r)
}

func (g *gateway) cookieSecure(r *http.Request) bool {
	switch g.cfg.CookieSecure {
	case "always":
		return true
	case "never":
		return false
	}
	return g.effectiveProto(r) == "https"
}

func setBaseHeaders(h http.Header) {
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
}

func writeText(w http.ResponseWriter, status int, text string, extra map[string]string) {
	h := w.Header()
	setBaseHeaders(h)
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(text)))
	for k, v := range extra {
		h.Set(k, v)
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, text)
}

func writeHTML(w http.ResponseWriter, status int, body string, extra map[string]string) {
	h := w.Header()
	setBaseHeaders(h)
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
	h.Set("X-Frame-Options", "DENY")
	for k, v := range extra {
		h.Set(k, v)
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func writeRedirect(w http.ResponseWriter, status int, location string, extra map[string]string) {
	h := w.Header()
	setBaseHeaders(h)
	h.Set("Location", location)
	h.Set("Content-Length", "0")
	for k, v := range extra {
		h.Set(k, v)
	}
	w.WriteHeader(status)
}

func queryParamOf(rawURL, name string) (string, bool) {
	q := strings.IndexByte(rawURL, '?')
	if q < 0 {
		return "", false
	}
	query := rawURL[q+1:]
	if h := strings.IndexByte(query, '#'); h >= 0 {
		query = query[:h]
	}
	for _, segment := range strings.Split(query, "&") {
		if segment == "" {
			continue
		}
		rawKey, rawValue := segment, ""
		if eq := strings.IndexByte(segment, '='); eq >= 0 {
			rawKey, rawValue = segment[:eq], segment[eq+1:]
		}
		key := decodeSafe(strings.ReplaceAll(rawKey, "+", " "))
		if key != name {
			continue
		}
		return decodeSafe(strings.ReplaceAll(rawValue, "+", " ")), true
	}
	return "", false
}

func rawPathOf(r *http.Request) string {
	uri := r.RequestURI
	if uri == "" {
		return r.URL.EscapedPath()
	}
	if q := strings.IndexByte(uri, '?'); q >= 0 {
		uri = uri[:q]
	}
	return uri
}

type trackerWriter struct {
	w      http.ResponseWriter
	status int
	bytes  int64
}

func (t *trackerWriter) Header() http.Header { return t.w.Header() }

func (t *trackerWriter) WriteHeader(code int) {
	if t.status == 0 {
		t.status = code
		t.w.WriteHeader(code)
	}
}

func (t *trackerWriter) Write(p []byte) (int, error) {
	if t.status == 0 {
		t.status = http.StatusOK
	}
	n, err := t.w.Write(p)
	t.bytes += int64(n)
	return n, err
}

func (t *trackerWriter) Flush() {
	if f, ok := t.w.(http.Flusher); ok {
		f.Flush()
	}
}

type requestState struct {
	auth  string
	scope string
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	tw := &trackerWriter{w: w}
	state := &requestState{auth: "none"}
	defer func() {
		if rec := recover(); rec != nil {
			if tw.status == 0 {
				writeText(tw, http.StatusInternalServerError, "Internal Server Error\n", nil)
			}
		}
		status := tw.status
		if status == 0 {
			status = http.StatusOK
		}
		path := rawPathOf(r)
		var scope *string
		if state.scope != "" {
			s := state.scope
			scope = &s
		}
		g.log(AccessLog{
			Time:   g.now().UTC().Format("2006-01-02T15:04:05.000Z"),
			Event:  "access",
			IP:     g.clientIP(r),
			Method: r.Method,
			Path:   path,
			Status: status,
			Bytes:  tw.bytes,
			MS:     time.Since(started).Milliseconds(),
			Auth:   state.auth,
			Scope:  scope,
		})
	}()

	g.handle(tw, r, state)
}

func (g *gateway) handle(w http.ResponseWriter, r *http.Request, state *requestState) {
	pathname := r.URL.Path
	rawURL := r.RequestURI
	if rawURL == "" {
		rawURL = r.URL.RequestURI()
	}

	if pathname == "/login" {
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			g.handleLoginGet(w, r)
		case http.MethodPost:
			g.handleLoginPost(w, r, state)
		default:
			writeText(w, http.StatusMethodNotAllowed, "Method Not Allowed\n", map[string]string{"Allow": "GET, POST"})
		}
		return
	}

	if pathname == "/logout" {
		if r.Method != http.MethodPost {
			writeText(w, http.StatusMethodNotAllowed, "Method Not Allowed\n", map[string]string{"Allow": "POST"})
			return
		}
		state.auth = "logout"
		writeRedirect(w, http.StatusSeeOther, "/login", map[string]string{
			"Set-Cookie": buildClearSessionCookie(g.cfg, g.cookieSecure(r)),
		})
		return
	}

	auth := g.authenticate(r)
	if auth.level == "locked" {
		state.auth = "locked"
		writeText(w, http.StatusTooManyRequests, "Too Many Requests\n", map[string]string{"Retry-After": strconv.Itoa(auth.retryAfter)})
		return
	}
	if auth.level == "none" {
		if auth.bad {
			state.auth = "failed"
		}
		g.respondUnauthenticated(w, r, auth.bad)
		return
	}

	state.auth = auth.method
	if auth.level == "full" {
		state.scope = "full"
		if pathname == "/" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			writeRedirect(w, http.StatusFound, "/player", nil)
			return
		}
		if pathname == playlistPath {
			g.handlePlaylist(w, r)
			return
		}
		g.proxyRequest(w, r)
		return
	}

	// Playback-token scope: read-only, playlist + EPG + channels listed in the playlist.
	state.scope = "playback"
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeText(w, http.StatusForbidden, "Forbidden: playback token is read-only\n", nil)
		return
	}
	if pathname == playlistPath {
		g.handlePlaylist(w, r)
		return
	}
	allowed, available := g.getAllowedPaths()
	if !available {
		writeText(w, http.StatusServiceUnavailable, "Service Unavailable: playlist cache unavailable\n", nil)
		return
	}
	_, rawOK := allowed[rawPathOf(r)]
	_, pathOK := allowed[r.URL.Path]
	_, escapedOK := allowed[r.URL.EscapedPath()]
	if !rawOK && !pathOK && !escapedOK {
		writeText(w, http.StatusForbidden, "Forbidden: path not in playlist\n", nil)
		return
	}
	g.proxyRequest(w, r)
}

type authResult struct {
	level      string // full | token | none | locked
	method     string
	bad        bool
	retryAfter int
}

func (g *gateway) authenticate(r *http.Request) authResult {
	cookies := parseCookies(strings.Join(r.Header.Values("Cookie"), "; "))
	if value := cookies[g.cfg.CookieName]; value != "" && verifySession(g.cfg, value, g.now()) {
		return authResult{level: "full", method: "session"}
	}

	if authz := r.Header.Get("Authorization"); len(authz) >= 6 && strings.EqualFold(authz[:5], "Basic") && (authz[5] == ' ' || authz[5] == '\t') {
		ip := g.clientIP(r)
		if wait := g.lim.retryAfter(ip, g.now()); wait > 0 {
			return authResult{level: "locked", retryAfter: wait}
		}
		if user, pass, ok := parseBasicAuth(authz); ok && verifyCredentials(user, pass, g.cfg) {
			g.lim.reset(ip)
			return authResult{level: "full", method: "basic"}
		}
		g.lim.recordFailure(ip, g.now())
		return authResult{level: "none", bad: true}
	}

	rawURL := r.RequestURI
	if rawURL == "" {
		rawURL = r.URL.RequestURI()
	}
	if tokenValue, found := queryParamOf(rawURL, g.cfg.TokenParam); found {
		if safeEqualStr(tokenValue, g.cfg.PlaybackToken) {
			return authResult{level: "token", method: "token"}
		}
		return authResult{level: "none", bad: true}
	}

	return authResult{level: "none"}
}

func (g *gateway) respondUnauthenticated(w http.ResponseWriter, r *http.Request, bad bool) {
	accept := strings.ToLower(r.Header.Get("Accept"))
	wantsHTML := strings.Contains(accept, "text/html")
	_, hasAuthHeader := r.Header["Authorization"]
	if !bad && !hasAuthHeader && wantsHTML && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		rawURL := r.RequestURI
		if rawURL == "" {
			rawURL = r.URL.RequestURI()
		}
		next := "/player"
		if rawURL != "/" {
			next = safeNext(rawURL, "/player")
		}
		writeRedirect(w, http.StatusFound, "/login?next="+encodeURIComponent(next), nil)
		return
	}
	writeText(w, http.StatusUnauthorized, "Unauthorized\n", map[string]string{
		"WWW-Authenticate": fmt.Sprintf(`Basic realm="%s", charset="UTF-8"`, g.cfg.Realm),
	})
}

func (g *gateway) handleLoginGet(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.URL.Query().Get("next"), "/player")
	cookies := parseCookies(strings.Join(r.Header.Values("Cookie"), "; "))
	if value := cookies[g.cfg.CookieName]; value != "" && verifySession(g.cfg, value, g.now()) {
		writeRedirect(w, http.StatusSeeOther, next, nil)
		return
	}
	writeHTML(w, http.StatusOK, renderLoginPage(g.cfg.AuthUser, next, "", false, 0), nil)
}

func (g *gateway) handleLoginPost(w http.ResponseWriter, r *http.Request, state *requestState) {
	contentType := strings.ToLower(r.Header.Get("Content-Type"))
	if !strings.HasPrefix(contentType, "application/x-www-form-urlencoded") {
		writeText(w, http.StatusUnsupportedMediaType, "Unsupported Media Type\n", nil)
		return
	}
	ip := g.clientIP(r)
	if locked := g.lim.retryAfter(ip, g.now()); locked > 0 {
		state.auth = "locked"
		writeHTML(w, http.StatusTooManyRequests,
			renderLoginPage(g.cfg.AuthUser, "/player", "尝试次数过多，请稍后再试", true, locked),
			map[string]string{"Retry-After": strconv.Itoa(locked)})
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxLoginBodyBytes+1))
	if err != nil {
		writeText(w, http.StatusBadRequest, "Bad Request\n", nil)
		return
	}
	if len(body) > maxLoginBodyBytes {
		writeText(w, http.StatusRequestEntityTooLarge, "Payload Too Large\n", nil)
		return
	}
	form, _ := url.ParseQuery(string(body))
	username := form.Get("username")
	password := form.Get("password")
	next := safeNext(form.Get("next"), "/player")

	if verifyCredentials(username, password, g.cfg) {
		g.lim.reset(ip)
		state.auth = "password"
		state.scope = "full"
		token := signSession(g.cfg, g.now())
		writeRedirect(w, http.StatusSeeOther, next, map[string]string{
			"Set-Cookie": buildSessionCookie(g.cfg, token, g.cookieSecure(r), g.cfg.SessionTTLSeconds),
		})
		return
	}

	g.lim.recordFailure(ip, g.now())
	wait := g.lim.retryAfter(ip, g.now())
	state.auth = "failed"
	if wait > 0 {
		writeHTML(w, http.StatusTooManyRequests,
			renderLoginPage(g.cfg.AuthUser, next, "尝试次数过多，请稍后再试", true, wait),
			map[string]string{"Retry-After": strconv.Itoa(wait)})
		return
	}
	writeHTML(w, http.StatusUnauthorized, renderLoginPage(g.cfg.AuthUser, next, "用户名或密码错误", false, 0), nil)
}

func (g *gateway) baseRequestURL(rawPath string) (*url.URL, error) {
	combined := joinPath(g.upstreamBasePath, rawPath)
	return url.Parse(g.cfg.UpstreamOrigin + combined)
}

type upstreamPlaylistResponse struct {
	status int
	body   string
}

func (g *gateway) fetchUpstreamPlaylist() (*upstreamPlaylistResponse, error) {
	ctx, cancel := context.WithTimeout(context.Background(), g.cfg.UpstreamTimeout)
	defer cancel()
	u, err := url.Parse(g.cfg.UpstreamURL + playlistPath)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Host = g.cfg.UpstreamHost
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", "rtp2httpd-auth-gateway/"+Version)
	if g.cfg.UpstreamToken != "" {
		req.Header.Set("Cookie", "r2h-token="+encodeURIComponent(g.cfg.UpstreamToken))
	}
	resp, err := g.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxPlaylistBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxPlaylistBytes {
		return nil, errors.New("upstream playlist too large")
	}
	return &upstreamPlaylistResponse{status: resp.StatusCode, body: string(data)}, nil
}

func (g *gateway) storePlaylistCache(paths map[string]struct{}) {
	g.cacheMu.Lock()
	g.cache = &playlistCacheEntry{at: g.now(), paths: paths}
	g.cacheMu.Unlock()
}

func (g *gateway) getAllowedPaths() (map[string]struct{}, bool) {
	g.cacheMu.Lock()
	var stale *playlistCacheEntry
	if g.cache != nil && g.now().Sub(g.cache.at) < g.cfg.PlaylistCache {
		paths := g.cache.paths
		g.cacheMu.Unlock()
		return paths, true
	}
	stale = g.cache
	if g.inflight != nil {
		f := g.inflight
		g.cacheMu.Unlock()
		<-f.done
		return f.paths, f.available
	}
	f := &playlistFlight{done: make(chan struct{})}
	g.inflight = f
	g.cacheMu.Unlock()

	res, err := g.fetchUpstreamPlaylist()
	var paths map[string]struct{}
	available := false
	if err == nil && res.status == http.StatusOK {
		paths = parsePlaylistInfo(res.body)
		available = true
		g.storePlaylistCache(paths)
	} else if stale != nil {
		paths = stale.paths
		available = true
	}

	g.cacheMu.Lock()
	f.paths = paths
	f.available = available
	if g.inflight == f {
		g.inflight = nil
	}
	close(f.done)
	g.cacheMu.Unlock()
	return paths, available
}

func (g *gateway) handlePlaylist(w http.ResponseWriter, r *http.Request) {
	upstreamRes, err := g.fetchUpstreamPlaylist()
	if err != nil {
		writeText(w, http.StatusBadGateway, "Bad Gateway: upstream playlist unavailable\n", nil)
		return
	}
	if upstreamRes.status != http.StatusOK {
		writeText(w, http.StatusBadGateway, fmt.Sprintf("Bad Gateway: upstream playlist returned %d\n", upstreamRes.status), nil)
		return
	}
	publicOrigin := g.publicOriginOf(r)
	publicHost := ""
	if u, err := url.Parse(publicOrigin); err == nil {
		publicHost = strings.ToLower(u.Host)
	}
	body := transformPlaylist(upstreamRes.body, PlaylistOptions{
		PublicOrigin:   publicOrigin,
		UpstreamOrigin: g.cfg.UpstreamOrigin,
		UpstreamHosts:  g.upstreamHosts,
		PublicHost:     publicHost,
		Token:          g.cfg.PlaybackToken,
		TokenParam:     g.cfg.TokenParam,
	})
	g.storePlaylistCache(parsePlaylistInfo(upstreamRes.body))

	h := w.Header()
	setBaseHeaders(h)
	h.Set("Content-Type", "audio/x-mpegurl; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, body)
	}
}

func (g *gateway) rewriteLocation(location string, r *http.Request) string {
	if location == "" {
		return location
	}
	out := location
	if out == g.cfg.UpstreamOrigin {
		out = g.publicOriginOf(r) + "/"
	} else if strings.HasPrefix(out, g.cfg.UpstreamOrigin+"/") ||
		strings.HasPrefix(out, g.cfg.UpstreamOrigin+"?") ||
		strings.HasPrefix(out, g.cfg.UpstreamOrigin+"#") {
		out = g.publicOriginOf(r) + out[len(g.cfg.UpstreamOrigin):]
	}
	return stripQueryParamFromURL(out, "r2h-token")
}

func (g *gateway) proxyRequest(w http.ResponseWriter, r *http.Request) {
	rawURL := r.RequestURI
	if rawURL == "" {
		rawURL = r.URL.RequestURI()
	}
	rawPath, rawQuery := rawURL, ""
	if q := strings.IndexByte(rawURL, '?'); q >= 0 {
		rawPath, rawQuery = rawURL[:q], rawURL[q+1:]
	}
	cleanQuery := stripQueryParam(rawQuery, g.cfg.TokenParam)

	target, err := g.baseRequestURL(rawPath)
	if err != nil {
		writeText(w, http.StatusBadGateway, "Bad Gateway: invalid upstream path\n", nil)
		return
	}
	target.RawQuery = cleanQuery

	headers := make(http.Header)
	for name, values := range r.Header {
		lower := strings.ToLower(name)
		if hopByHopHeaders[lower] || lower == "authorization" || lower == "cookie" || lower == "host" ||
			lower == "x-forwarded-for" || lower == "x-real-ip" || lower == "x-forwarded-host" || lower == "x-forwarded-proto" ||
			lower == "accept-encoding" || lower == "content-length" {
			continue
		}
		for _, v := range values {
			headers.Add(name, v)
		}
	}
	ip := g.clientIP(r)
	headers.Set("Accept-Encoding", "identity")
	headers.Set("X-Forwarded-For", ip)
	headers.Set("X-Real-IP", ip)
	headers.Set("X-Forwarded-Host", g.publicHostOf(r))
	headers.Set("X-Forwarded-Proto", g.effectiveProto(r))
	if g.cfg.UpstreamToken != "" {
		headers.Set("Cookie", "r2h-token="+encodeURIComponent(g.cfg.UpstreamToken))
	}

	var body io.ReadCloser
	contentLength := int64(0)
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodDelete:
		// No request body is forwarded for these methods.
	default:
		body = r.Body
		contentLength = r.ContentLength
	}
	outReq := (&http.Request{
		Method:        r.Method,
		URL:           target,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        headers,
		Host:          g.cfg.UpstreamHost,
		Body:          body,
		ContentLength: contentLength,
	}).WithContext(r.Context())

	resp, err := g.http.Do(outReq)
	if err != nil {
		writeText(w, http.StatusBadGateway, "Bad Gateway: upstream unavailable\n", nil)
		return
	}
	defer resp.Body.Close()

	dest := w.Header()
	for name, values := range resp.Header {
		lower := strings.ToLower(name)
		if hopByHopHeaders[lower] || lower == "set-cookie" {
			continue
		}
		if lower == "location" {
			for i, v := range values {
				values[i] = g.rewriteLocation(v, r)
			}
		}
		for _, v := range values {
			dest.Add(name, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	buf := make([]byte, requestBodyBufSize)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if readErr != nil {
			return
		}
	}
}
