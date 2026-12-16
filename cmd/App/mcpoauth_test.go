package main

import (
	"lumina/internal/config"
	"lumina/internal/httpserver"
	"lumina/internal/modules/mcp"
	"lumina/internal/ratelimit"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/require"
)

func passAuth(next echo.HandlerFunc) echo.HandlerFunc { return next }

// mcpOAuthServer is /v1/mcp and what mcpOAuthModule adds for cfg.
func mcpOAuthServer(cfg config.Config) (*echo.Echo, bool) {
	opts := mcp.Options{
		Identify: passAuth, Limits: ratelimit.NewStore(), Connections: mcp.NewConnections(nil), PublicBaseURL: cfg.MCPPublicBaseURL,
	}
	oauth := mcpOAuthModule(cfg, nil, &opts)
	modules := []httpserver.Module{mcp.New(opts)}
	if oauth != nil {
		modules = append(modules, oauth)
	}
	return httpserver.New(config.Config{}, httpserver.Deps{Auth: noAuth, Modules: modules}), oauth != nil
}

var mcpOAuthRoutes = []struct{ method, path string }{
	{http.MethodGet, "/.well-known/oauth-protected-resource"},
	{http.MethodGet, "/.well-known/oauth-protected-resource/v1/mcp"},
	{http.MethodGet, "/.well-known/oauth-authorization-server"},
	{http.MethodOptions, "/oauth/token"},
	{http.MethodPost, "/oauth/register"},
	{http.MethodGet, "/oauth/authorize"},
	{http.MethodPost, "/oauth/token"},
	{http.MethodPost, "/oauth/revoke"},
	{http.MethodGet, "/v1/oauth/requests/6f1f7a7e-0000-4000-8000-000000000000"},
	{http.MethodPost, "/v1/oauth/requests/6f1f7a7e-0000-4000-8000-000000000000/approve"},
	{http.MethodPost, "/v1/oauth/requests/6f1f7a7e-0000-4000-8000-000000000000/deny"},
	{http.MethodGet, "/v1/mcp"},
	{http.MethodDelete, "/v1/mcp"},
}

// Off, or on without both base URLs, the server is exactly what it was.
func TestMCPOAuthStaysDarkUnlessFullyConfigured(t *testing.T) {
	const api, web = "https://api.lumina.test", "https://app.lumina.test"
	for name, cfg := range map[string]config.Config{
		"default":    {MCPPublicBaseURL: api, WebAppBaseURL: web},
		"false":      {MCPOAuthEnabled: "false", MCPPublicBaseURL: api, WebAppBaseURL: web},
		"no web app": {MCPOAuthEnabled: "true", MCPPublicBaseURL: api},
		"no api":     {MCPOAuthEnabled: "true", WebAppBaseURL: web},
		"not a url":  {MCPOAuthEnabled: "true", MCPPublicBaseURL: api, WebAppBaseURL: "app.lumina.test"},
	} {
		srv, mounted := mcpOAuthServer(cfg)
		require.False(t, mounted, name)
		for _, r := range mcpOAuthRoutes {
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, httptest.NewRequest(r.method, r.path, nil))
			require.Equal(t, http.StatusNotFound, rec.Code, "%s: %s %s", name, r.method, r.path)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/mcp", nil))
		require.Equal(t, http.StatusUnauthorized, rec.Code, name)
		require.Empty(t, rec.Header().Get("WWW-Authenticate"), name)
	}
}

func TestMCPOAuthMountsWhenOn(t *testing.T) {
	srv, mounted := mcpOAuthServer(config.Config{
		MCPOAuthEnabled: "TRUE", MCPPublicBaseURL: "https://api.lumina.test", WebAppBaseURL: "https://app.lumina.test",
	})
	require.True(t, mounted)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/mcp", nil))
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Header().Get("WWW-Authenticate"), "https://api.lumina.test/.well-known/oauth-protected-resource/v1/mcp")
}
