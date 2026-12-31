package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// safeEqualStr compares two strings in constant time without leaking length.
func safeEqualStr(a, b string) bool {
	da := sha256.Sum256([]byte(a))
	db := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(da[:], db[:]) == 1
}

// verifyCredentials checks username and password in constant time (both run).
func verifyCredentials(user, pass string, cfg *Config) bool {
	userOK := safeEqualStr(user, cfg.AuthUser)
	passOK := safeEqualStr(pass, cfg.AuthPassword)
	return userOK && passOK
}

// signSession creates a stateless cookie value: base64url("exp\nuser").hmac
func signSession(cfg *Config, now time.Time) string {
	exp := now.Unix() + cfg.SessionTTLSeconds
	payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%d\n%s", exp, cfg.AuthUser)))
	sig := base64.RawURLEncoding.EncodeToString(hmacSHA256Key(cfg.SessionKey, []byte(payload)))
	return payload + "." + sig
}

func hmacSHA256Key(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}

func verifySession(cfg *Config, value string, now time.Time) bool {
	if value == "" || len(value) > 512 {
		return false
	}
	dot := strings.IndexByte(value, '.')
	if dot <= 0 || dot != strings.LastIndexByte(value, '.') {
		return false
	}
	payload := value[:dot]
	sig := value[dot+1:]
	expected := hmacSHA256Key(cfg.SessionKey, []byte(payload))
	given, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || len(given) != len(expected) || subtle.ConstantTimeCompare(given, expected) != 1 {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return false
	}
	nl := strings.IndexByte(string(raw), '\n')
	if nl < 0 {
		return false
	}
	exp, err := strconv.ParseInt(string(raw[:nl]), 10, 64)
	if err != nil || exp <= now.Unix() {
		return false
	}
	return safeEqualStr(string(raw[nl+1:]), cfg.AuthUser)
}

func parseCookies(header string) map[string]string {
	out := make(map[string]string)
	if header == "" {
		return out
	}
	for _, part := range strings.Split(header, ";") {
		i := strings.IndexByte(part, '=')
		if i < 0 {
			continue
		}
		name := strings.TrimSpace(part[:i])
		if name == "" {
			continue
		}
		if _, exists := out[name]; exists {
			continue
		}
		value := strings.TrimSpace(part[i+1:])
		if len(value) >= 2 && strings.HasPrefix(value, `"`) && strings.HasSuffix(value, `"`) {
			value = value[1 : len(value)-1]
		}
		out[name] = value
	}
	return out
}

func buildSessionCookie(cfg *Config, value string, secure bool, maxAgeSeconds int64) string {
	parts := []string{
		cfg.CookieName + "=" + value,
		"Path=/",
		"HttpOnly",
		"SameSite=Lax",
		fmt.Sprintf("Max-Age=%d", maxAgeSeconds),
	}
	if secure {
		parts = append(parts, "Secure")
	}
	return strings.Join(parts, "; ")
}

func buildClearSessionCookie(cfg *Config, secure bool) string {
	parts := []string{
		cfg.CookieName + "=",
		"Path=/",
		"HttpOnly",
		"SameSite=Lax",
		"Max-Age=0",
	}
	if secure {
		parts = append(parts, "Secure")
	}
	return strings.Join(parts, "; ")
}

var reBasicAuth = regexp.MustCompile(`(?i)^Basic\s+([A-Za-z0-9+/=]+)\s*$`)

func parseBasicAuth(header string) (user, pass string, ok bool) {
	m := reBasicAuth.FindStringSubmatch(strings.TrimSpace(header))
	if m == nil {
		return "", "", false
	}
	decoded, err := base64.StdEncoding.DecodeString(m[1])
	if err != nil {
		return "", "", false
	}
	colon := strings.IndexByte(string(decoded), ':')
	if colon < 0 {
		return "", "", false
	}
	return string(decoded[:colon]), string(decoded[colon+1:]), true
}
