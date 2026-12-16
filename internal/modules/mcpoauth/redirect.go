package mcpoauth

import (
	"net/url"
	"slices"
	"sort"
	"strings"
)

// maxRedirectLen bounds one registered redirect URI.
const maxRedirectLen = 2048

func isLoopback(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// acceptableRedirect allows https anywhere, and http on the loopback interface
// (RFC 8252). No fragment, no user info, and a plain ASCII host: the consent
// page shows that host, so it must not be able to look like another one.
func acceptableRedirect(raw string) bool {
	if len(raw) > maxRedirectLen || strings.Contains(raw, "#") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || !plainHost(u.Hostname()) {
		return false
	}
	return u.Scheme == "https" || (u.Scheme == "http" && isLoopback(u.Hostname()))
}

func plainHost(host string) bool {
	if host == "" {
		return false
	}
	return !strings.ContainsFunc(host, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '.' && r != '-' && r != ':'
	})
}

// matchesRegistered reports whether presented is one of the registered URIs:
// exactly, or, for a loopback http URI, on any port (RFC 8252 §7.3).
func matchesRegistered(presented string, registered []string) bool {
	if slices.Contains(registered, presented) {
		return true
	}
	asked, err := url.Parse(presented)
	if err != nil || !acceptableRedirect(presented) || asked.Scheme != "http" {
		return false
	}
	return slices.ContainsFunc(registered, func(r string) bool {
		known, err := url.Parse(r)
		return err == nil && known.Scheme == "http" && known.Hostname() == asked.Hostname() &&
			known.EscapedPath() == asked.EscapedPath() && known.RawQuery == asked.RawQuery
	})
}

// redirectURL is base with params added to whatever query it already has.
// Empty values are left out.
func redirectURL(base string, params map[string]string) string {
	names := make([]string, 0, len(params))
	for name, value := range params {
		if value != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString(base)
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
		if strings.HasSuffix(base, "?") || strings.HasSuffix(base, "&") {
			sep = ""
		}
	}
	for _, name := range names {
		// %20, not "+": some clients decode the query as a path.
		b.WriteString(sep + name + "=" + strings.ReplaceAll(url.QueryEscape(params[name]), "+", "%20"))
		sep = "&"
	}
	return b.String()
}

// redirectHost is what the consent page shows: where the answer is sent. In
// lower case, as the browser will read it: cIaude.ai must not pass for
// claude.ai.
func redirectHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}
