package main

import (
	"context"
	"encoding/json"
	"lumina/internal/auth"
	"lumina/internal/config"
	"lumina/internal/httpserver"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// The clients' router pages read the dashboard, and the module serves it only
// when the app asks it to.
func TestRouterDashboardIsServed(t *testing.T) {
	a, pool := qaAgent(t, "")
	keys := auth.NewKeyset(auth.Key{Kid: "t", Secret: []byte("test-secret-test-secret-test-0000")})
	user := uuid.New()
	_, err := pool.Exec(context.Background(), `
		INSERT INTO users (id, email, password_hash, is_verified, username, tier, created_at, updated_at)
		VALUES ($1, $2, 'x', true, 'dash', 'pro', now(), now())`, user, user.String()+"@test")
	require.NoError(t, err)
	token, err := keys.MintAccess(user, time.Now(), "")
	require.NoError(t, err)

	srv := httpserver.New(config.Config{}, httpserver.Deps{Auth: auth.Middleware(keys, auth.PGUsers(pool)), Modules: a.routerModules()})
	req := httptest.NewRequest(http.MethodGet, "/v1/router/dashboard", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.EqualValues(t, 0, body["requests"])
}
