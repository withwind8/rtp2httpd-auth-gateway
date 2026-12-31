package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Version is the gateway version, reported by --version, logs and the login page.
const Version = "2.0.0"

// Config holds the fully validated runtime configuration.
type Config struct {
	AuthUser       string
	AuthPassword   string
	UpstreamURL    string
	UpstreamOrigin string
	UpstreamHost   string
	PublicBaseURL  string
	TokenParam     string
	ListenHost     string
	Port           int

	SessionTTLSeconds int64
	CookieName        string
	CookieSecure      string

	TrustProxy    bool
	Realm         string
	UpstreamToken string

	PlaylistCache   time.Duration
	UpstreamTimeout time.Duration

	LoginMaxAttempts int
	LoginWindow      time.Duration
	LoginLockout     time.Duration

	TLSCertFile string
	TLSKeyFile  string

	SessionKey    []byte
	PlaybackToken string
}

var (
	reAuthUser   = regexp.MustCompile(`^[^\s:]{1,64}$`)
	reTokenParam = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)
	reCookieName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

func readEnvOrFile(env map[string]string, name string) (string, error) {
	if file := env[name+"_FILE"]; file != "" {
		raw, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("%s_FILE cannot be read", name)
		}
		s := string(raw)
		s = strings.TrimSuffix(s, "\r\n")
		s = strings.TrimSuffix(s, "\n")
		return s, nil
	}
	return env[name], nil
}

func parseBool(value string, fallback bool) bool {
	if value == "" {
		return fallback
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func parseIntEnv(env map[string]string, name string, fallback, min, max int) (int, error) {
	raw := env[name]
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < min || n > max {
		return 0, fmt.Errorf("%s must be an integer between %d and %d", name, min, max)
	}
	return n, nil
}

func parseFloatEnv(env map[string]string, name string, fallback, min float64) (float64, error) {
	raw := env[name]
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || n < min {
		return 0, fmt.Errorf("%s must be a number >= %g", name, min)
	}
	return n, nil
}

func validateOrigin(raw, name string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("%s must be a valid http(s) URL", name)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", fmt.Errorf("%s must be an origin such as https://iptv.example.com (no path)", name)
	}
	return u.Scheme + "://" + u.Host, nil
}

// loadConfig loads and validates configuration from an environment map.
// Error messages never include secret values.
func loadConfig(env map[string]string) (*Config, error) {
	authUser := strings.TrimSpace(env["AUTH_USER"])
	if authUser == "" {
		authUser = "iptv"
	}
	if !reAuthUser.MatchString(authUser) {
		return nil, errors.New(`AUTH_USER must be 1-64 characters and must not contain whitespace or ":"`)
	}

	authPassword, err := readEnvOrFile(env, "AUTH_PASSWORD")
	if err != nil {
		return nil, err
	}
	if utf8.RuneCountInString(authPassword) < 8 {
		return nil, errors.New("AUTH_PASSWORD (or AUTH_PASSWORD_FILE) is required and must be at least 8 characters")
	}

	upstreamRaw := strings.TrimSpace(env["UPSTREAM_URL"])
	if upstreamRaw == "" {
		upstreamRaw = "http://127.0.0.1:5140"
	}
	upstreamRaw = strings.TrimRight(upstreamRaw, "/")
	upstream, err := url.Parse(upstreamRaw)
	if err != nil || (upstream.Scheme != "http" && upstream.Scheme != "https") || upstream.Host == "" {
		return nil, errors.New("UPSTREAM_URL must be a valid http(s) URL")
	}
	upstreamPath := strings.TrimRight(upstream.EscapedPath(), "/")
	if upstreamPath == "/" {
		upstreamPath = ""
	}

	publicBaseURL := strings.TrimRight(strings.TrimSpace(env["PUBLIC_BASE_URL"]), "/")
	if publicBaseURL != "" {
		publicBaseURL, err = validateOrigin(publicBaseURL, "PUBLIC_BASE_URL")
		if err != nil {
			return nil, err
		}
	}

	tokenParam := strings.TrimSpace(env["TOKEN_PARAM"])
	if tokenParam == "" {
		tokenParam = "gw_token"
	}
	if !reTokenParam.MatchString(tokenParam) {
		return nil, errors.New("TOKEN_PARAM must match [A-Za-z0-9_-]{1,32}")
	}

	sessionTTL, err := parseIntEnv(env, "SESSION_TTL_SECONDS", 7*24*3600, 60, 1<<31-1)
	if err != nil {
		return nil, err
	}

	listenHost := strings.TrimSpace(env["LISTEN_HOST"])
	if listenHost == "" {
		listenHost = "0.0.0.0"
	}
	port, err := parseIntEnv(env, "PORT", 8080, 1, 65535)
	if err != nil {
		return nil, err
	}

	cookieSecure := strings.ToLower(strings.TrimSpace(env["COOKIE_SECURE"]))
	if cookieSecure == "" {
		cookieSecure = "auto"
	}
	if cookieSecure != "auto" && cookieSecure != "always" && cookieSecure != "never" {
		return nil, errors.New("COOKIE_SECURE must be one of: auto, always, never")
	}

	cookieName := strings.TrimSpace(env["COOKIE_NAME"])
	if cookieName == "" {
		cookieName = "iptv_session"
	}
	if !reCookieName.MatchString(cookieName) {
		return nil, errors.New("COOKIE_NAME must match [A-Za-z0-9_-]{1,64}")
	}

	tlsCertFile := strings.TrimSpace(env["TLS_CERT_FILE"])
	tlsKeyFile := strings.TrimSpace(env["TLS_KEY_FILE"])
	if (tlsCertFile != "") != (tlsKeyFile != "") {
		return nil, errors.New("TLS_CERT_FILE and TLS_KEY_FILE must be set together")
	}

	upstreamToken, err := readEnvOrFile(env, "UPSTREAM_TOKEN")
	if err != nil {
		return nil, err
	}

	playlistCacheSeconds, err := parseFloatEnv(env, "PLAYLIST_CACHE_SECONDS", 60, 0)
	if err != nil {
		return nil, err
	}
	upstreamTimeoutMS, err := parseIntEnv(env, "UPSTREAM_TIMEOUT_MS", 8000, 500, 120000)
	if err != nil {
		return nil, err
	}
	maxAttempts, err := parseIntEnv(env, "LOGIN_MAX_ATTEMPTS", 5, 1, 1000)
	if err != nil {
		return nil, err
	}
	windowSeconds, err := parseIntEnv(env, "LOGIN_WINDOW_SECONDS", 900, 10, 86400)
	if err != nil {
		return nil, err
	}
	lockoutSeconds, err := parseIntEnv(env, "LOGIN_LOCKOUT_SECONDS", 900, 10, 86400)
	if err != nil {
		return nil, err
	}

	realm := strings.NewReplacer(`"`, "", `\`, "").Replace(env["AUTH_REALM"])
	if realm == "" {
		realm = "rtp2httpd"
	}

	// Derive keys and the deterministic playback token from the password.
	// Changing the password invalidates all sessions and all embedded stream URLs.
	rootKey := pbkdf2SHA256(
		[]byte(authPassword+"\n"+authUser),
		[]byte("rtp2httpd-auth-gateway/v1"),
		150000,
		32,
	)
	sessionKey := hmacSHA256(rootKey, []byte("session-v1"))
	playbackToken := base64.RawURLEncoding.EncodeToString(hmacSHA256(rootKey, []byte("playback-v1")))

	return &Config{
		AuthUser:          authUser,
		AuthPassword:      authPassword,
		UpstreamURL:       upstream.Scheme + "://" + upstream.Host + upstreamPath,
		UpstreamOrigin:    upstream.Scheme + "://" + upstream.Host,
		UpstreamHost:      upstream.Host,
		PublicBaseURL:     publicBaseURL,
		TokenParam:        tokenParam,
		ListenHost:        listenHost,
		Port:              port,
		SessionTTLSeconds: int64(sessionTTL),
		CookieName:        cookieName,
		CookieSecure:      cookieSecure,
		TrustProxy:        parseBool(env["TRUST_PROXY"], true),
		Realm:             realm,
		UpstreamToken:     upstreamToken,
		PlaylistCache:     time.Duration(playlistCacheSeconds * float64(time.Second)),
		UpstreamTimeout:   time.Duration(upstreamTimeoutMS) * time.Millisecond,
		LoginMaxAttempts:  maxAttempts,
		LoginWindow:       time.Duration(windowSeconds) * time.Second,
		LoginLockout:      time.Duration(lockoutSeconds) * time.Second,
		TLSCertFile:       tlsCertFile,
		TLSKeyFile:        tlsKeyFile,
		SessionKey:        sessionKey,
		PlaybackToken:     playbackToken,
	}, nil
}

func hmacSHA256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}

// pbkdf2SHA256 is a small RFC 8018 PBKDF2 implementation so the gateway keeps
// zero third-party dependencies.
func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	prf := hmac.New(sha256.New, password)
	hashLen := prf.Size()
	numBlocks := (keyLen + hashLen - 1) / hashLen
	dk := make([]byte, 0, numBlocks*hashLen)
	u := make([]byte, hashLen)
	t := make([]byte, hashLen)
	var idx [4]byte
	for block := 1; block <= numBlocks; block++ {
		prf.Reset()
		prf.Write(salt)
		binary.BigEndian.PutUint32(idx[:], uint32(block))
		prf.Write(idx[:])
		u = prf.Sum(u[:0])
		copy(t, u)
		for i := 1; i < iter; i++ {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(u[:0])
			for j := range t {
				t[j] ^= u[j]
			}
		}
		dk = append(dk, t...)
	}
	return dk[:keyLen]
}
