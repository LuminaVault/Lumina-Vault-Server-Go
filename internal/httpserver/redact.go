package httpserver

import (
	"slices"
	"strings"
)

// tokenParam is the path parameter that holds a secret: an invitation token,
// or a device's push token.
const tokenParam = ":token"

// tokenPrefixes are the paths followed by a secret. They cover a request that
// matched no route, such as a mistyped method, where the route can't tell.
var tokenPrefixes = []string{"/v1/team-invitations/", "/v1/devices/"}

// loggedPath is path as logs and traces may show it: a secret segment is
// replaced with ":token". route is the matched route, or "".
func loggedPath(route, path string) string {
	if slices.Contains(strings.Split(route, "/"), tokenParam) {
		return route
	}
	for _, prefix := range tokenPrefixes {
		rest, ok := strings.CutPrefix(path, prefix)
		if !ok || rest == "" {
			continue
		}
		_, tail, more := strings.Cut(rest, "/")
		if more {
			tail = "/" + tail
		}
		return prefix + tokenParam + tail
	}
	return path
}
