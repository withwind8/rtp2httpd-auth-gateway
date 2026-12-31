package main

import (
	"net/url"
	"regexp"
	"strings"
)

// Playlist helpers: rewrite rtp2httpd M3U output so that every URL points to
// the public origin of this gateway and carries the playback token.

var (
	reAttr              = regexp.MustCompile(`(?i)\b(x-tvg-url|url-tvg|catchup-source)="([^"]*)"`)
	reAttrInfo          = regexp.MustCompile(`(?i)\b(x-tvg-url|url-tvg)="([^"]*)"`)
	reScheme            = regexp.MustCompile(`(?i)^[a-z][a-z0-9+.-]*:`)
	reHTTPPrefix        = regexp.MustCompile(`(?i)^https?://`)
	reAbsPathAndQuery   = regexp.MustCompile(`(?i)^https?://[^/?#]+([^#]*)`)
	reAbsHost           = regexp.MustCompile(`(?i)^https?://([^/?#]+)`)
	reNetPathPrefix     = regexp.MustCompile(`(?i)^//[^/?#]+`)
	reSchemeWithSlashes = regexp.MustCompile(`(?i)^https?://[^/?#]+`)
)

// DecodeSafe percent-decodes a string, returning it unchanged when invalid.
func decodeSafe(value string) string {
	out, err := url.PathUnescape(value)
	if err != nil {
		return value
	}
	return out
}

// stripQueryParam removes one query parameter from a raw query string,
// preserving all others verbatim.
func stripQueryParam(rawQuery, name string) string {
	if rawQuery == "" {
		return ""
	}
	kept := make([]string, 0, 4)
	for _, segment := range strings.Split(rawQuery, "&") {
		if segment == "" {
			continue
		}
		rawKey := segment
		if eq := strings.IndexByte(segment, '='); eq >= 0 {
			rawKey = segment[:eq]
		}
		key := decodeSafe(strings.ReplaceAll(rawKey, "+", " "))
		if key == name {
			continue
		}
		kept = append(kept, segment)
	}
	return strings.Join(kept, "&")
}

// stripQueryParamFromURL removes one query parameter from a URL (absolute or
// relative), keeping the rest verbatim.
func stripQueryParamFromURL(rawURL, name string) string {
	if !strings.Contains(rawURL, "?") {
		return rawURL
	}
	beforeHash, hash := rawURL, ""
	if idx := strings.IndexByte(rawURL, '#'); idx >= 0 {
		beforeHash, hash = rawURL[:idx], rawURL[idx:]
	}
	qIdx := strings.IndexByte(beforeHash, '?')
	base := beforeHash[:qIdx]
	query := stripQueryParam(beforeHash[qIdx+1:], name)
	if query != "" {
		return base + "?" + query + hash
	}
	return base + hash
}

// addTokenParam appends (or replaces) a query parameter without re-encoding
// the URL.
func addTokenParam(rawURL, token, param string) string {
	beforeHash, hash := rawURL, ""
	if idx := strings.IndexByte(rawURL, '#'); idx >= 0 {
		beforeHash, hash = rawURL[:idx], rawURL[idx:]
	}
	base := beforeHash
	query := ""
	if qIdx := strings.IndexByte(beforeHash, '?'); qIdx >= 0 {
		base = beforeHash[:qIdx]
		query = stripQueryParam(beforeHash[qIdx+1:], param)
	}
	if query != "" {
		query += "&"
	}
	return base + "?" + query + param + "=" + token + hash
}

// pathAndQueryOf returns path + query of an absolute http(s) URL, or "/".
func pathAndQueryOf(rawURL string) string {
	m := reAbsPathAndQuery.FindStringSubmatch(rawURL)
	if m == nil {
		return "/"
	}
	rest := m[1]
	if rest == "" {
		return "/"
	}
	if !strings.HasPrefix(rest, "/") {
		return "/" + rest
	}
	return rest
}

func hostOfAbsoluteURL(rawURL string) string {
	m := reAbsHost.FindStringSubmatch(rawURL)
	if m == nil {
		return ""
	}
	return strings.ToLower(m[1])
}

// PlaylistOptions controls playlist URL rewriting.
type PlaylistOptions struct {
	PublicOrigin   string
	UpstreamOrigin string
	UpstreamHosts  map[string]bool
	PublicHost     string
	Token          string
	TokenParam     string
}

func rewriteAttributeValue(value string, o PlaylistOptions) string {
	if value == "" {
		return value
	}
	if strings.HasPrefix(value, "/") && !strings.HasPrefix(value, "//") {
		return addTokenParam(o.PublicOrigin+value, o.Token, o.TokenParam)
	}
	if reHTTPPrefix.MatchString(value) {
		host := hostOfAbsoluteURL(value)
		if o.UpstreamHosts[host] {
			rest := reSchemeWithSlashes.ReplaceAllString(value, "")
			if !strings.HasPrefix(rest, "/") {
				rest = "/" + rest
			}
			return addTokenParam(o.PublicOrigin+rest, o.Token, o.TokenParam)
		}
		if o.PublicHost != "" && host == o.PublicHost {
			return addTokenParam(o.PublicOrigin+pathAndQueryOf(value), o.Token, o.TokenParam)
		}
	}
	// External URLs (e.g. tvg-logo, third-party EPG) are left untouched.
	return value
}

func rewriteURLLine(trimmed string, o PlaylistOptions) string {
	if strings.HasPrefix(trimmed, "/") && !strings.HasPrefix(trimmed, "//") {
		return addTokenParam(o.PublicOrigin+trimmed, o.Token, o.TokenParam)
	}
	if reHTTPPrefix.MatchString(trimmed) {
		return addTokenParam(o.PublicOrigin+pathAndQueryOf(trimmed), o.Token, o.TokenParam)
	}
	if strings.HasPrefix(trimmed, "//") && reNetPathPrefix.MatchString(trimmed) {
		rest := reNetPathPrefix.ReplaceAllString(trimmed, "")
		if !strings.HasPrefix(rest, "/") {
			rest = "/" + rest
		}
		return addTokenParam(o.PublicOrigin+rest, o.Token, o.TokenParam)
	}
	if reScheme.MatchString(trimmed) {
		// Non-HTTP schemes (rtp://, rtsp://, ...) are not reachable through the gateway.
		return trimmed
	}
	// Relative path (e.g. "Group/Channel" or "./x")
	rel := strings.TrimPrefix(trimmed, "./")
	rel = strings.TrimLeft(rel, "/")
	return addTokenParam(o.PublicOrigin+"/"+rel, o.Token, o.TokenParam)
}

func replaceAttrs(line string, fn func(name, value string) string) string {
	idxs := reAttr.FindAllStringSubmatchIndex(line, -1)
	if idxs == nil {
		return line
	}
	var b strings.Builder
	last := 0
	for _, m := range idxs {
		b.WriteString(line[last:m[0]])
		name := line[m[2]:m[3]]
		value := line[m[4]:m[5]]
		b.WriteString(name)
		b.WriteString(`="`)
		b.WriteString(fn(name, value))
		b.WriteString(`"`)
		last = m[1]
	}
	b.WriteString(line[last:])
	return b.String()
}

// transformPlaylist rewrites every URL/attribute in a raw rtp2httpd M3U.
func transformPlaylist(text string, o PlaylistOptions) string {
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	for _, rawLine := range lines {
		eol := ""
		line := rawLine
		if strings.HasSuffix(line, "\r") {
			line = line[:len(line)-1]
			eol = "\r"
		}
		outLine := line
		if strings.HasPrefix(line, "#") {
			outLine = replaceAttrs(line, func(name, value string) string {
				return rewriteAttributeValue(value, o)
			})
		} else if strings.TrimSpace(line) != "" {
			outLine = rewriteURLLine(strings.TrimSpace(line), o)
		}
		out = append(out, outLine+eol)
	}
	return strings.Join(out, "\n")
}

func addPath(set map[string]struct{}, pathWithQuery string) {
	if pathWithQuery == "" {
		return
	}
	p := pathWithQuery
	if idx := strings.IndexByte(p, '#'); idx >= 0 {
		p = p[:idx]
	}
	if idx := strings.IndexByte(p, '?'); idx >= 0 {
		p = p[:idx]
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if p == "" {
		return
	}
	set[p] = struct{}{}
	if decoded := decodeSafe(p); decoded != p {
		set[decoded] = struct{}{}
	}
}

func addPathFromValue(set map[string]struct{}, value string) {
	v := strings.TrimSpace(value)
	if v == "" {
		return
	}
	switch {
	case reHTTPPrefix.MatchString(v):
		addPath(set, pathAndQueryOf(v))
	case strings.HasPrefix(v, "//") && reNetPathPrefix.MatchString(v):
		rest := reNetPathPrefix.ReplaceAllString(v, "")
		if !strings.HasPrefix(rest, "/") {
			rest = "/" + rest
		}
		addPath(set, rest)
	case reScheme.MatchString(v):
		// Ignore non-HTTP schemes.
	case strings.HasPrefix(v, "/"):
		addPath(set, v)
	case !strings.HasPrefix(v, "#"):
		addPath(set, "/"+strings.TrimPrefix(v, "./"))
	}
}

// parsePlaylistInfo extracts every playback path referenced by a raw playlist:
// channel URL lines plus x-tvg-url / url-tvg EPG endpoints.
func parsePlaylistInfo(text string) map[string]struct{} {
	paths := make(map[string]struct{})
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if strings.HasPrefix(line, "#") {
			for _, m := range reAttrInfo.FindAllStringSubmatch(line, -1) {
				addPathFromValue(paths, m[2])
			}
		} else if strings.TrimSpace(line) != "" {
			addPathFromValue(paths, strings.TrimSpace(line))
		}
	}
	return paths
}

// encodeURIComponent mimics JavaScript encodeURIComponent, which is used for
// cookie values and the login "next" parameter.
func encodeURIComponent(value string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '!' || c == '~' || c == '*' || c == '\'' || c == '(' || c == ')' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&0x0f])
	}
	return b.String()
}
