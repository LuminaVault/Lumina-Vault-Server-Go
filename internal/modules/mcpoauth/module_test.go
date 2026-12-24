package mcpoauth_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"lumina/internal/auth"
	"lumina/internal/chunkindex"
	"lumina/internal/config"
	"lumina/internal/connectedapps"
	"lumina/internal/devicerpc"
	"lumina/internal/devicetools"
	"lumina/internal/embedding"
	"lumina/internal/httpserver"
	"lumina/internal/memorystore"
	"lumina/internal/modules/mcp"
	"lumina/internal/modules/mcpoauth"
	"lumina/internal/ratelimit"
	"lumina/internal/soul"
	"lumina/internal/vaultaccess"
	"lumina/internal/vaultfiles"
	"lumina/internal/vaultindex"
	"lumina/internal/vaultpaths"
	"lumina/parity/scenario"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

const (
	issuer   = "https://api.test"
	webApp   = "https://app.test"
	callback = "https://claude.ai/api/mcp/auth_callback"
	resource = issuer + "/v1/mcp"
	verifier = "a-verifier-a-verifier-a-verifier-a-verifier-0"
)

var (
	alice = uuid.MustParse("A11CE000-0000-4000-8000-000000000001")
	bob   = uuid.MustParse("B0B00000-0000-4000-8000-000000000002")
	keys  = auth.NewKeyset(auth.Key{Kid: "t", Secret: []byte("test-secret-test-secret-test-0000")})
)

type offlineBroker struct{}

func (offlineBroker) Request(context.Context, uuid.UUID, devicerpc.Command) (devicerpc.Result, error) {
	return devicerpc.Result{}, devicerpc.ErrTimeout
}

// stubApps offers one tool of one app to everybody.
type stubApps struct{}

func (stubApps) Tools(context.Context, uuid.UUID, []string) ([]connectedapps.AppTool, error) {
	return nil, nil
}

func (stubApps) Call(context.Context, uuid.UUID, string, map[string]any) (string, error) {
	return `{"from":"app"}`, nil
}

type clock struct {
	mu     sync.Mutex
	offset time.Duration
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Add(c.offset)
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.offset += d
}

type env struct {
	t     *testing.T
	pool  *pgxpool.Pool
	srv   http.Handler
	clock *clock
}

func setup(t *testing.T) env {
	t.Helper()
	pool := database(t)
	paths := vaultpaths.Paths{Root: filepath.Join(t.TempDir(), "vault")}
	memories := memorystore.New(pool, nil)
	chunks, links := chunkindex.NewChunkRepository(pool), chunkindex.NewLinkRepository(pool)
	indexer := chunkindex.NewIndexer(chunks, embedding.Deterministic{}, links)
	limits, conns, clk := ratelimit.NewStore(), mcp.NewConnections(pool), &clock{}
	conns.AcceptOAuthTokens()
	oauth, err := mcpoauth.New(mcpoauth.Options{
		Pool: pool, Connections: conns, Limits: limits, PublicBaseURL: issuer + "/", WebAppURL: webApp,
		Apps: []mcpoauth.App{{ID: "norviq", Name: "Norviq"}, {ID: "aaru", Name: "Aaru"}}, Now: clk.now,
	})
	require.NoError(t, err)
	module := mcp.New(mcp.Options{
		Identify: auth.Identify(keys, auth.PGUsers(pool)), Limits: limits, VaultAccess: vaultaccess.New(pool), Connections: conns,
		Service: mcp.NewService(mcp.ServiceDeps{
			Pool: pool, Paths: paths,
			Status: vaultindex.New(pool, vaultfiles.NewStore(pool, paths), links), Links: links,
			Hybrid: chunkindex.NewHybrid(memories, chunks), Embeddings: embedding.Deterministic{},
			Backfill: chunkindex.NewBackfiller(pool, paths, indexer), Indexer: indexer, Memories: memories,
			Personal: devicetools.New(pool, offlineBroker{}, nil),
			Soul:     soul.New(paths, filepath.Join(t.TempDir(), "hermes")),
		}),
		PublicBaseURL: issuer, ConnectedApps: stubApps{}, ConnectedAppIDs: []string{"norviq", "aaru"},
		ResourceMetadataURL: oauth.ResourceMetadataURL(),
	})
	srv := httpserver.New(config.Config{CORSAllowedOrigins: []string{webApp}},
		httpserver.Deps{Auth: auth.Middleware(keys, auth.PGUsers(pool)), Modules: []httpserver.Module{module, oauth}})
	return env{t: t, pool: pool, srv: srv, clock: clk}
}

func (v env) session(user uuid.UUID) string {
	v.t.Helper()
	tok, err := scenario.Mint(keys, user)
	require.NoError(v.t, err)
	return tok
}

// send makes one request; headers are name, value pairs.
func (v env) send(method, target, body string, headers ...string) *httptest.ResponseRecorder {
	v.t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	v.srv.ServeHTTP(rec, req)
	return rec
}

func object(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &m), rec.Body.String())
	return m
}

func (v env) form(path string, fields ...string) *httptest.ResponseRecorder {
	v.t.Helper()
	values := url.Values{}
	for i := 0; i+1 < len(fields); i += 2 {
		values.Set(fields[i], fields[i+1])
	}
	return v.send(http.MethodPost, path, values.Encode(), "Content-Type", "application/x-www-form-urlencoded")
}

func (v env) client(name string, redirects ...string) string {
	v.t.Helper()
	if len(redirects) == 0 {
		redirects = []string{callback}
	}
	body, err := json.Marshal(map[string]any{"client_name": name, "redirect_uris": redirects, "token_endpoint_auth_method": "client_secret_post"})
	require.NoError(v.t, err)
	rec := v.send(http.MethodPost, "/oauth/register", string(body), "Content-Type", "application/json")
	require.Equal(v.t, http.StatusCreated, rec.Code, rec.Body.String())
	out := object(v.t, rec)
	require.Equal(v.t, "none", out["token_endpoint_auth_method"])
	require.NotContains(v.t, out, "client_secret")
	return out["client_id"].(string)
}

func challenge() string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func authorizeURL(clientID string, change ...string) string {
	q := url.Values{
		"client_id": {clientID}, "redirect_uri": {callback}, "response_type": {"code"}, "state": {"s t&te"},
		"code_challenge": {challenge()}, "code_challenge_method": {"S256"}, "resource": {resource}, "scope": {"vault:read offline_access"},
	}
	for i := 0; i+1 < len(change); i += 2 {
		if change[i+1] == "" {
			q.Del(change[i])
			continue
		}
		q.Set(change[i], change[i+1])
	}
	return "/oauth/authorize?" + q.Encode()
}

// started is a request waiting on the consent page, with its browser's cookie.
type started struct{ id, cookie string }

func (v env) start(clientID string, change ...string) started {
	v.t.Helper()
	rec := v.send(http.MethodGet, authorizeURL(clientID, change...), "")
	require.Equal(v.t, http.StatusFound, rec.Code, rec.Body.String())
	require.Equal(v.t, "no-store", rec.Header().Get("Cache-Control"))
	consent, err := url.Parse(rec.Header().Get("Location"))
	require.NoError(v.t, err)
	require.Equal(v.t, webApp+"/oauth/consent", consent.Scheme+"://"+consent.Host+consent.Path)
	id := consent.Query().Get("request")
	cookies := rec.Result().Cookies()
	require.Len(v.t, cookies, 1)
	c := cookies[0]
	require.Equal(v.t, "lv_oauth", c.Name)
	require.Equal(v.t, "/v1/oauth/requests/"+id, c.Path)
	require.Empty(v.t, c.Domain, "host only: no other subdomain sees it")
	require.True(v.t, c.HttpOnly)
	require.True(v.t, c.Secure)
	require.Equal(v.t, http.SameSiteLaxMode, c.SameSite)
	require.Equal(v.t, 600, c.MaxAge)
	return started{id: id, cookie: c.Name + "=" + c.Value}
}

// consent calls the consent API: action is "", "/approve" or "/deny".
func (v env) consent(user uuid.UUID, s started, action, body string) *httptest.ResponseRecorder {
	v.t.Helper()
	method := http.MethodPost
	if action == "" {
		method = http.MethodGet
	}
	return v.send(method, "/v1/oauth/requests/"+s.id+action, body,
		"Authorization", "Bearer "+v.session(user), "Cookie", s.cookie, "Content-Type", "application/json", "Origin", webApp)
}

// approvedCode walks authorize and consent and returns the code.
func (v env) approvedCode(user uuid.UUID, clientID, body string) string {
	v.t.Helper()
	rec := v.consent(user, v.start(clientID), "/approve", body)
	require.Equal(v.t, http.StatusOK, rec.Code, rec.Body.String())
	back, err := url.Parse(object(v.t, rec)["redirectTo"].(string))
	require.NoError(v.t, err)
	require.Equal(v.t, callback, back.Scheme+"://"+back.Host+back.Path)
	require.Equal(v.t, "s t&te", back.Query().Get("state"))
	require.Equal(v.t, issuer, back.Query().Get("iss"))
	return back.Query().Get("code")
}

func (v env) exchange(clientID, code string, change ...string) *httptest.ResponseRecorder {
	v.t.Helper()
	fields := append([]string{
		"grant_type", "authorization_code", "code", code, "client_id", clientID, "code_verifier", verifier,
		"redirect_uri", callback, "resource", resource,
	}, change...)
	return v.form("/oauth/token", fields...)
}

type tokens struct{ client, access, refresh, scope string }

func (v env) tokensFrom(clientID string, rec *httptest.ResponseRecorder) tokens {
	v.t.Helper()
	require.Equal(v.t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(v.t, "no-store", rec.Header().Get("Cache-Control"))
	out := object(v.t, rec)
	require.Equal(v.t, "Bearer", out["token_type"])
	require.InDelta(v.t, 3600, out["expires_in"], 0)
	return tokens{client: clientID, access: out["access_token"].(string), refresh: out["refresh_token"].(string), scope: out["scope"].(string)}
}

func (v env) connect(user uuid.UUID, name, body string) tokens {
	v.t.Helper()
	clientID := v.client(name)
	return v.tokensFrom(clientID, v.exchange(clientID, v.approvedCode(user, clientID, body)))
}

func (v env) refresh(tk tokens) *httptest.ResponseRecorder {
	v.t.Helper()
	return v.form("/oauth/token", "grant_type", "refresh_token", "refresh_token", tk.refresh, "client_id", tk.client)
}

func (v env) requireOAuthError(code string, rec *httptest.ResponseRecorder) {
	v.t.Helper()
	require.Equal(v.t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Equal(v.t, code, object(v.t, rec)["error"])
}

func (v env) ping(bearer string, headers ...string) *httptest.ResponseRecorder {
	v.t.Helper()
	return v.send(http.MethodPost, "/v1/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`,
		append([]string{"Authorization", "Bearer " + bearer}, headers...)...)
}

// tool runs one tools/call and returns structuredContent.
func (v env) tool(bearer, name, args string) map[string]any {
	v.t.Helper()
	rec := v.send(http.MethodPost, "/v1/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`,
		"Authorization", "Bearer "+bearer)
	require.Equal(v.t, http.StatusOK, rec.Code, rec.Body.String())
	result, ok := object(v.t, rec)["result"].(map[string]any)
	require.True(v.t, ok, rec.Body.String())
	return result["structuredContent"].(map[string]any)
}

func (v env) connections(user uuid.UUID) []any {
	v.t.Helper()
	rec := v.send(http.MethodGet, "/v1/me/agent-connections", "", "Authorization", "Bearer "+v.session(user))
	require.Equal(v.t, http.StatusOK, rec.Code)
	return object(v.t, rec)["connections"].([]any)
}

func TestDiscoveryNamesTheEndpoints(t *testing.T) {
	v := setup(t)
	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/v1/mcp"} {
		rec := v.send(http.MethodGet, path, "")
		require.Equal(t, http.StatusOK, rec.Code)
		require.JSONEq(t, `{"resource":"https://api.test/v1/mcp","resource_name":"LuminaVault","authorization_servers":["https://api.test"],
			"scopes_supported":["vault:read","vault:write","offline_access"],"bearer_methods_supported":["header"]}`, rec.Body.String())
	}
	rec := v.send(http.MethodGet, "/.well-known/oauth-authorization-server", "")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	doc := object(t, rec)
	require.Equal(t, issuer, doc["issuer"])
	require.Equal(t, issuer+"/oauth/authorize", doc["authorization_endpoint"])
	require.Equal(t, issuer+"/oauth/token", doc["token_endpoint"])
	require.Equal(t, issuer+"/oauth/register", doc["registration_endpoint"])
	require.Equal(t, issuer+"/oauth/revoke", doc["revocation_endpoint"])
	require.Equal(t, []any{"S256"}, doc["code_challenge_methods_supported"])
	require.Equal(t, true, doc["authorization_response_iss_parameter_supported"])
	require.Contains(t, doc["scopes_supported"], "offline_access")
}

func TestUnauthenticatedCallIsPointedAtTheMetadata(t *testing.T) {
	v := setup(t)
	want := `Bearer realm="luminavault", resource_metadata="https://api.test/.well-known/oauth-protected-resource/v1/mcp"`
	rec := v.send(http.MethodPost, "/v1/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Equal(t, want, rec.Header().Get("WWW-Authenticate"))
	rec = v.ping("lv_oat_nobody")
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Equal(t, want+`, error="invalid_token"`, rec.Header().Get("WWW-Authenticate"))
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		rec = v.send(method, "/v1/mcp", "")
		require.Equal(t, http.StatusMethodNotAllowed, rec.Code)
		require.Equal(t, http.MethodPost, rec.Header().Get("Allow"))
	}
}

func TestOnlyThePublicEndpointsTakeAnyOrigin(t *testing.T) {
	v := setup(t)
	const stranger = "https://inspector.example"
	for _, path := range []string{
		"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/v1/mcp",
		"/.well-known/oauth-authorization-server", "/oauth/register", "/oauth/token", "/oauth/revoke",
	} {
		pre := v.send(http.MethodOptions, path, "", "Origin", stranger, "Access-Control-Request-Method", "POST")
		require.Equal(t, http.StatusNoContent, pre.Code, path)
		require.Equal(t, []string{"*"}, pre.Header().Values("Access-Control-Allow-Origin"), path)
		require.Empty(t, pre.Header().Get("Access-Control-Allow-Credentials"), path)
		require.Contains(t, pre.Header().Get("Access-Control-Allow-Headers"), "Content-Type")
	}
	rec := v.send(http.MethodGet, "/.well-known/oauth-authorization-server", "", "Origin", stranger)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []string{"*"}, rec.Header().Values("Access-Control-Allow-Origin"))
	rec = v.send(http.MethodPost, "/oauth/token", "grant_type=x", "Origin", stranger)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "*", rec.Header().Get("Access-Control-Allow-Origin"), "errors are readable too")

	tk := v.connect(alice, "Claude", `{}`)
	require.Equal(t, http.StatusForbidden, v.ping(tk.access, "Origin", stranger).Code)
	require.Equal(t, http.StatusForbidden, v.ping(tk.access, "Origin", webApp).Code, "MCP refuses every browser")
	s := v.start(tk.client)
	require.Equal(t, http.StatusForbidden, v.send(http.MethodGet, "/v1/oauth/requests/"+s.id, "", "Origin", stranger,
		"Authorization", "Bearer "+v.session(alice), "Cookie", s.cookie).Code)
	shown := v.consent(alice, s, "", "")
	require.Equal(t, http.StatusOK, shown.Code)
	require.Equal(t, webApp, shown.Header().Get("Access-Control-Allow-Origin"))
	require.Equal(t, "true", shown.Header().Get("Access-Control-Allow-Credentials"), "the page sends the cookie")
}

func TestRegistrationTakesHTTPSOrLoopbackOnly(t *testing.T) {
	v := setup(t)
	for _, uris := range []string{
		`[]`, `["http://evil.example/cb"]`, `["https://x.example/cb#frag"]`, `["https://user@x.example/cb"]`, `["javascript:alert(1)"]`,
		`["https://x.example/cb","http://192.168.1.2/cb"]`, `["https://clаude.ai/cb"]`, `["https:///cb"]`, `["cursor://cb"]`,
	} {
		rec := v.send(http.MethodPost, "/oauth/register", `{"redirect_uris":`+uris+`}`)
		require.Equal(t, http.StatusBadRequest, rec.Code, uris)
		require.Equal(t, "invalid_redirect_uri", object(t, rec)["error"], uris)
	}
	for _, body := range []string{`nope`, `null`, `[]`, ``} {
		v.requireOAuthError("invalid_client_metadata", v.send(http.MethodPost, "/oauth/register", body))
	}
	big := v.send(http.MethodPost, "/oauth/register", `{"client_name":"`+strings.Repeat("a", 17<<10)+`"}`)
	require.Equal(t, http.StatusRequestEntityTooLarge, big.Code)

	// RFC 8252: a loopback client listens on whatever port it got.
	local := v.client("Claude Code", "http://localhost:4567/callback")
	require.Equal(t, http.StatusFound, v.send(http.MethodGet, authorizeURL(local, "redirect_uri", "http://localhost:9999/callback"), "").Code)
	require.Equal(t, http.StatusBadRequest, v.send(http.MethodGet, authorizeURL(local, "redirect_uri", "http://localhost:9999/other"), "").Code)
	require.Equal(t, http.StatusBadRequest, v.send(http.MethodGet, authorizeURL(v.client("Claude"), "redirect_uri", "https://claude.ai:444/api/mcp/auth_callback"), "").Code)
}

func TestClientNameIsCleanedForTheConsentPage(t *testing.T) {
	v := setup(t)
	s := v.start(v.client("  Cla\u202eude\u200b\n " + strings.Repeat("x", 200)))
	name := object(t, v.consent(alice, s, "", ""))["clientName"].(string)
	require.Equal(t, "Claude "+strings.Repeat("x", 53), name)
	s = v.start(v.client("\u200b"))
	require.Equal(t, "MCP client", object(t, v.consent(alice, s, "", ""))["clientName"])
}

// Anyone can register any address, so an unanswered request must never send
// the browser to one: the link would be an open redirect on this API's name.
func TestAuthorizeOnlyEverRedirectsToTheConsentPage(t *testing.T) {
	v := setup(t)
	id := v.client("Claude")
	for name, target := range map[string]string{
		"unknown client":       authorizeURL("lv_oc_nope"),
		"unregistered address": authorizeURL(id, "redirect_uri", "https://evil.example/cb"),
		"no address":           authorizeURL(id, "redirect_uri", ""),
		"not the code flow":    authorizeURL(id, "response_type", "token"),
		"no response type":     authorizeURL(id, "response_type", ""),
		"plain PKCE":           authorizeURL(id, "code_challenge_method", "plain"),
		"no PKCE":              authorizeURL(id, "code_challenge", ""),
		"another resource":     authorizeURL(id, "resource", "https://other.example/mcp"),
		"endless state":        authorizeURL(id, "state", strings.Repeat("s", 4<<10+1)),
		"repeated parameter":   authorizeURL(id) + "&client_id=" + id,
	} {
		rec := v.send(http.MethodGet, target, "")
		require.Equal(t, http.StatusBadRequest, rec.Code, name)
		require.Empty(t, rec.Header().Get("Location"), name)
		require.Contains(t, rec.Header().Get("Content-Type"), "text/plain", name)
		require.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"), name)
		require.Empty(t, rec.Result().Cookies(), name)
	}
}

func TestConsentShowsTheHostAsTheBrowserReadsIt(t *testing.T) {
	v := setup(t)
	const lookalike = "https://cIaude.ai/cb"
	id := v.client("Claude", lookalike)
	rec := v.consent(alice, v.start(id, "redirect_uri", lookalike), "", "")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "ciaude.ai", object(t, rec)["redirectHost"])
}

func TestRegistrationsThatNeverConnectedArePurged(t *testing.T) {
	v := setup(t)
	unused := v.client("Unused")
	used := v.connect(alice, "Used", `{}`).client
	v.clock.advance(31 * 24 * time.Hour)
	waiting := v.client("Waiting")
	var ids []string
	require.NoError(t, v.pool.QueryRow(context.Background(), `SELECT array_agg(id) FROM mcp_oauth_clients`).Scan(&ids))
	require.ElementsMatch(t, []string{used, waiting}, ids)
	require.NotContains(t, ids, unused)
}

func TestConsentShowsWhoAsksAndNeedsASession(t *testing.T) {
	v := setup(t)
	s := v.start(v.client("Claude"))
	rec := v.send(http.MethodGet, "/v1/oauth/requests/"+s.id, "", "Cookie", s.cookie)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	rec = v.consent(alice, s, "", "")
	require.Equal(t, http.StatusOK, rec.Code)
	got := object(t, rec)
	require.Equal(t, strings.ToUpper(s.id), got["id"])
	require.Equal(t, "Claude", got["clientName"])
	require.Equal(t, "claude.ai", got["redirectHost"])
	require.Equal(t, []any{map[string]any{"id": "norviq", "name": "Norviq"}, map[string]any{"id": "aaru", "name": "Aaru"}}, got["connectedApps"])
	require.NotEmpty(t, got["expiresAt"])
}

func TestConsentIsBoundToTheBrowserAndTheAccount(t *testing.T) {
	v := setup(t)
	id := v.client("Claude")
	s, other := v.start(id), v.start(id)
	for _, action := range []string{"", "/approve", "/deny"} {
		for _, cookie := range []string{"", "lv_oauth=guess", other.cookie} {
			rec := v.consent(alice, started{id: s.id, cookie: cookie}, action, `{}`)
			require.Equal(t, http.StatusForbidden, rec.Code, action+cookie)
			require.Contains(t, rec.Body.String(), "oauth_request_wrong_browser")
		}
	}
	require.Equal(t, http.StatusOK, v.consent(alice, s, "", "").Code)
	for _, action := range []string{"", "/approve", "/deny"} {
		rec := v.consent(bob, s, action, `{}`)
		require.Equal(t, http.StatusForbidden, rec.Code, action)
		require.Contains(t, rec.Body.String(), "oauth_request_wrong_account")
	}
	require.Equal(t, http.StatusOK, v.consent(alice, s, "/approve", `{}`).Code, "the refusals changed nothing")
	for _, action := range []string{"", "/approve", "/deny"} {
		rec := v.consent(alice, s, action, `{}`)
		require.Equal(t, http.StatusNotFound, rec.Code, "answered once")
		require.Contains(t, rec.Body.String(), "oauth_request_expired")
	}
	v.clock.advance(11 * time.Minute)
	require.Equal(t, http.StatusNotFound, v.consent(alice, other, "", "").Code)
	require.Equal(t, http.StatusNotFound, v.consent(alice, started{id: "nope", cookie: s.cookie}, "", "").Code)
}

func TestApproveRefusesABadAnswerWithoutSpendingTheRequest(t *testing.T) {
	v := setup(t)
	s := v.start(v.client("Claude"))
	for body, want := range map[string]string{
		`{"access":"admin"}`:                         "invalid_access",
		`{"connectedAppGrants":["nope"]}`:            "invalid_connected_app",
		`{"name":"` + strings.Repeat("a", 61) + `"}`: "name_too_long",
	} {
		rec := v.consent(alice, s, "/approve", body)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Contains(t, rec.Body.String(), want)
	}
	require.Equal(t, http.StatusOK, v.consent(alice, s, "/approve", `{}`).Code)
}

func TestDenySaysSoToTheClient(t *testing.T) {
	v := setup(t)
	s := v.start(v.client("Claude"), "state", "")
	rec := v.consent(alice, s, "/deny", "")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, callback+"?error=access_denied&error_description=The%20user%20said%20no.&iss=https%3A%2F%2Fapi.test", object(t, rec)["redirectTo"])
	require.Empty(t, v.connections(alice))
}

func TestApprovalBecomesAnAgentConnectionWithNoGrants(t *testing.T) {
	v := setup(t)
	tk := v.connect(alice, "Claude", `{}`)
	require.True(t, strings.HasPrefix(tk.access, "lv_oat_"))
	require.Equal(t, "vault:read offline_access", tk.scope)
	require.Equal(t, http.StatusOK, v.ping(tk.access).Code)

	require.Contains(t, v.tool(tk.access, "memory_save", `{"content":"Prefers Go."}`)["message"], "read-only")
	require.Contains(t, v.tool(tk.access, "health_query", `{}`)["message"], "not allowed personal data")
	require.Contains(t, v.tool(tk.access, "norviq__anything", `{}`)["message"], "not allowed to use connected apps")

	list := v.connections(alice)
	require.Len(t, list, 1)
	row := list[0].(map[string]any)
	require.Equal(t, "Claude", row["name"])
	require.Equal(t, "other", row["clientKind"], "iOS knows four kinds and no more")
	require.Equal(t, "lv_oat_", row["tokenPrefix"])
	require.Equal(t, "read", row["access"])
	require.Equal(t, false, row["allowPersonalData"])
	require.Empty(t, row["connectedAppGrants"])
	require.NotEmpty(t, row["lastUsedAt"])
	require.Empty(t, v.connections(bob))
}

func TestApprovedGrantsAreTheConnectionsGrants(t *testing.T) {
	v := setup(t)
	tk := v.connect(alice, "Codex CLI", `{"name":" Work laptop ","access":"read_write","allowPersonalData":true,"connectedAppGrants":["norviq","norviq"]}`)
	require.Equal(t, "vault:read vault:write offline_access", tk.scope)
	require.Equal(t, false, v.tool(tk.access, "memory_save", `{"content":"Prefers Go."}`)["duplicate"])
	require.Equal(t, "health access not allowed by the user", v.tool(tk.access, "health_query", `{}`)["message"], "the key may ask; Apple consent still decides")
	require.Equal(t, "app", v.tool(tk.access, "norviq__anything", `{}`)["from"])
	require.Contains(t, v.tool(tk.access, "aaru__anything", `{}`)["message"], "not allowed to use connected apps")
	row := v.connections(alice)[0].(map[string]any)
	require.Equal(t, "Work laptop", row["name"])
	require.Equal(t, "codex", row["clientKind"])
	require.Equal(t, []any{"norviq"}, row["connectedAppGrants"])

	// Settings changes apply to the live token at once.
	rec := v.send(http.MethodPatch, "/v1/me/agent-connections/"+row["id"].(string), `{"access":"read"}`, "Authorization", "Bearer "+v.session(alice))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, v.tool(tk.access, "memory_save", `{"content":"Again."}`)["message"], "read-only")
}

func TestAccessTokenIsNeverASession(t *testing.T) {
	v := setup(t)
	tk := v.connect(alice, "Claude", `{"access":"read_write","allowPersonalData":true}`)
	s := v.start(tk.client)
	for _, r := range [][2]string{
		{http.MethodGet, "/v1/me/agent-connections"},
		{http.MethodPost, "/v1/me/agent-connections"},
		{http.MethodGet, "/v1/oauth/requests/" + s.id},
		{http.MethodPost, "/v1/oauth/requests/" + s.id + "/approve"},
	} {
		rec := v.send(r[0], r[1], `{}`, "Authorization", "Bearer "+tk.access, "Cookie", s.cookie)
		require.Equal(t, http.StatusUnauthorized, rec.Code, r[1])
	}
	require.Equal(t, http.StatusUnauthorized, v.ping(tk.refresh).Code, "a refresh token opens nothing")
}

func TestCodeBuysNothingForTheWrongHolder(t *testing.T) {
	v := setup(t)
	id, other := v.client("Claude"), v.client("Other")
	for name, change := range map[string][]string{
		"verifier": {"code_verifier", verifier + "x"},
		"client":   {"client_id", other},
		"redirect": {"redirect_uri", "https://evil.example/cb"},
		"resource": {"resource", "https://other.example/mcp"},
	} {
		code := v.approvedCode(alice, id, `{}`)
		v.requireOAuthError("invalid_grant", v.exchange(id, code, change...))
		rec := v.exchange(id, code)
		require.Equal(t, http.StatusBadRequest, rec.Code, "%s: a guessed code is spent", name)
	}
	require.Empty(t, v.connections(alice))
	v.requireOAuthError("invalid_grant", v.exchange(id, "nope"))
	code := v.approvedCode(alice, id, `{}`)
	v.clock.advance(61 * time.Second)
	v.requireOAuthError("invalid_grant", v.exchange(id, code))
}

func TestReplayedCodeEndsTheConnectionItMade(t *testing.T) {
	v := setup(t)
	id := v.client("Claude")
	code := v.approvedCode(alice, id, `{}`)
	tk := v.tokensFrom(id, v.exchange(id, code))
	require.Equal(t, http.StatusOK, v.ping(tk.access).Code)
	v.requireOAuthError("invalid_grant", v.exchange(id, code))
	require.Equal(t, http.StatusUnauthorized, v.ping(tk.access).Code)
	v.requireOAuthError("invalid_grant", v.refresh(tk))
	require.Empty(t, v.connections(alice))
}

func TestConcurrentExchangeMakesOneConnectionAtMost(t *testing.T) {
	v := setup(t)
	id := v.client("Claude")
	code := v.approvedCode(alice, id, `{}`)
	var wg sync.WaitGroup
	codes := make([]int, 6)
	for i := range codes {
		wg.Go(func() { codes[i] = v.exchange(id, code).Code })
	}
	wg.Wait()
	won := 0
	for _, c := range codes {
		if c == http.StatusOK {
			won++
		}
	}
	require.Equal(t, 1, won)
	var rows int
	require.NoError(t, v.pool.QueryRow(context.Background(), `SELECT count(*) FROM agent_connections`).Scan(&rows))
	require.Equal(t, 1, rows)
}

func TestRefreshReplacesBothTokens(t *testing.T) {
	v := setup(t)
	first := v.connect(alice, "Claude", `{"access":"read_write"}`)
	other := v.client("Other")
	v.requireOAuthError("invalid_grant", v.refresh(tokens{client: other, refresh: first.refresh}))
	second := v.tokensFrom(first.client, v.refresh(first))
	require.Equal(t, first.scope, second.scope)
	require.NotEqual(t, first.refresh, second.refresh)
	require.Equal(t, http.StatusUnauthorized, v.ping(first.access).Code)
	require.Equal(t, http.StatusOK, v.ping(second.access).Code)
	require.Len(t, v.connections(alice), 1, "the same connection")
}

func TestExpiredAccessTokenIsChallengedAndRefreshes(t *testing.T) {
	v := setup(t)
	tk := v.connect(alice, "Claude", `{}`)
	_, err := v.pool.Exec(context.Background(), `UPDATE mcp_oauth_tokens SET access_expires_at = NOW() - interval '1 second'`)
	require.NoError(t, err)
	rec := v.ping(tk.access)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Header().Get("WWW-Authenticate"), `error="invalid_token"`)
	require.Equal(t, http.StatusOK, v.ping(v.tokensFrom(tk.client, v.refresh(tk)).access).Code)

	v.clock.advance(31 * 24 * time.Hour)
	late := v.connect(alice, "Claude", `{}`)
	v.clock.advance(31 * 24 * time.Hour)
	v.requireOAuthError("invalid_grant", v.refresh(late))
}

func TestReplayedRefreshEndsTheConnectionButAParallelOneDoesNot(t *testing.T) {
	v := setup(t)
	first := v.connect(alice, "Claude", `{}`)
	second := v.tokensFrom(first.client, v.refresh(first))
	v.clock.advance(20 * time.Second)
	v.requireOAuthError("invalid_grant", v.refresh(first))
	require.Equal(t, http.StatusOK, v.ping(second.access).Code, "refreshing twice at once is not theft")
	v.clock.advance(20 * time.Second)
	v.requireOAuthError("invalid_grant", v.refresh(first))
	require.Equal(t, http.StatusUnauthorized, v.ping(second.access).Code)
	v.requireOAuthError("invalid_grant", v.refresh(second))
	require.Empty(t, v.connections(alice))
}

func TestRevokingInSettingsStopsAccessAndRefresh(t *testing.T) {
	v := setup(t)
	tk := v.connect(alice, "Claude", `{}`)
	id := v.connections(alice)[0].(map[string]any)["id"].(string)
	require.Equal(t, http.StatusNoContent, v.send(http.MethodDelete, "/v1/me/agent-connections/"+id, "", "Authorization", "Bearer "+v.session(alice)).Code)
	rec := v.ping(tk.access)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Header().Get("WWW-Authenticate"), "resource_metadata=")
	v.requireOAuthError("invalid_grant", v.refresh(tk))
}

func TestRevokeEndpointEndsTheConnection(t *testing.T) {
	v := setup(t)
	tk := v.connect(alice, "Claude", `{}`)
	for _, fields := range [][]string{{"token", "lv_oat_unknown"}, {"token", tk.refresh, "client_id", "lv_oc_other"}} {
		rec := v.form("/oauth/revoke", fields...)
		require.Equal(t, http.StatusOK, rec.Code)
		require.JSONEq(t, `{}`, rec.Body.String())
	}
	require.Equal(t, http.StatusOK, v.ping(tk.access).Code)
	require.Equal(t, http.StatusOK, v.form("/oauth/revoke", "token", tk.refresh, "client_id", tk.client).Code)
	require.Equal(t, http.StatusUnauthorized, v.ping(tk.access).Code)

	tk = v.connect(alice, "Claude", `{}`)
	require.Equal(t, http.StatusOK, v.form("/oauth/revoke", "token", tk.access).Code)
	require.Equal(t, http.StatusUnauthorized, v.ping(tk.access).Code)
	v.requireOAuthError("invalid_request", v.form("/oauth/revoke"))
}

func TestTokenEndpointErrors(t *testing.T) {
	v := setup(t)
	v.requireOAuthError("unsupported_grant_type", v.form("/oauth/token", "grant_type", "password"))
	v.requireOAuthError("invalid_request", v.form("/oauth/token"))
	v.requireOAuthError("invalid_request", v.form("/oauth/token", "grant_type", "authorization_code"))
	v.requireOAuthError("invalid_request", v.form("/oauth/token", "grant_type", "refresh_token"))
	v.requireOAuthError("invalid_request", v.send(http.MethodPost, "/oauth/token", "grant_type=a&grant_type=b"))
	v.requireOAuthError("invalid_request", v.send(http.MethodPost, "/oauth/token", "grant_type=%zz"))
	require.Equal(t, http.StatusRequestEntityTooLarge, v.form("/oauth/token", "grant_type", strings.Repeat("a", 17<<10)).Code)
}

func TestRegistrationIsLimitedInOAuthsOwnShape(t *testing.T) {
	v := setup(t)
	body := `{"client_name":"x","redirect_uris":["` + callback + `"]}`
	for range 100 {
		require.Equal(t, http.StatusCreated, v.send(http.MethodPost, "/oauth/register", body).Code)
	}
	rec := v.send(http.MethodPost, "/oauth/register", body, "Origin", "https://inspector.example")
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.Equal(t, "slow_down", object(t, rec)["error"])
	require.NotEmpty(t, rec.Header().Get("Retry-After"))
	require.Equal(t, "*", rec.Header().Get("Access-Control-Allow-Origin"))
	require.Equal(t, http.StatusCreated, v.send(http.MethodPost, "/oauth/register", body, "X-Forwarded-For", "203.0.113.9").Code)
}

func TestNoSecretIsStoredInTheClear(t *testing.T) {
	v := setup(t)
	id := v.client("Claude")
	s := v.start(id)
	rec := v.consent(alice, s, "/approve", `{}`)
	back, err := url.Parse(object(t, rec)["redirectTo"].(string))
	require.NoError(t, err)
	code := back.Query().Get("code")
	tk := v.tokensFrom(id, v.exchange(id, code))
	for _, table := range []string{"mcp_oauth_requests", "mcp_oauth_codes", "mcp_oauth_tokens", "mcp_oauth_refresh_tokens", "agent_connections"} {
		var dump string
		require.NoError(t, v.pool.QueryRow(context.Background(), `SELECT coalesce(string_agg(x::text, ' '), '') FROM `+table+` x`).Scan(&dump))
		require.NotEmpty(t, dump, table)
		for _, secret := range []string{code, tk.access, tk.refresh, strings.TrimPrefix(s.cookie, "lv_oauth=")} {
			require.NotContains(t, dump, secret, table)
		}
	}
}

func TestOldRequestsAndCodesArePurged(t *testing.T) {
	v := setup(t)
	tk := v.connect(alice, "Claude", `{}`)
	v.start(tk.client)
	v.clock.advance(11 * time.Minute)
	v.start(tk.client)
	var waiting int
	require.NoError(t, v.pool.QueryRow(context.Background(), `SELECT count(*) FROM mcp_oauth_requests`).Scan(&waiting))
	require.Equal(t, 1, waiting, "a request goes as soon as it expires")
	v.clock.advance(25 * time.Hour)
	v.start(tk.client)
	for table, want := range map[string]int{"mcp_oauth_requests": 1, "mcp_oauth_codes": 0, "mcp_oauth_tokens": 1} {
		var n int
		require.NoError(t, v.pool.QueryRow(context.Background(), `SELECT count(*) FROM `+table).Scan(&n))
		require.Equal(t, want, n, table)
	}
}

func TestDeletingTheAccountDeletesItsConnections(t *testing.T) {
	v := setup(t)
	tk := v.connect(alice, "Claude", `{}`)
	_, err := v.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, alice)
	require.NoError(t, err)
	require.Equal(t, http.StatusUnauthorized, v.ping(tk.access).Code)
	v.requireOAuthError("invalid_grant", v.refresh(tk))
}

func TestNewNeedsTwoOrigins(t *testing.T) {
	for _, c := range [][2]string{{"", webApp}, {issuer, ""}, {issuer + "/api", webApp}, {issuer, "app.test"}, {"ftp://api.test", webApp}, {issuer, webApp + "?x=1"}} {
		_, err := mcpoauth.New(mcpoauth.Options{PublicBaseURL: c[0], WebAppURL: c[1]})
		require.Error(t, err, c)
	}
	m, err := mcpoauth.New(mcpoauth.Options{PublicBaseURL: issuer + "/", WebAppURL: webApp + "/"})
	require.NoError(t, err)
	require.Equal(t, issuer+"/.well-known/oauth-protected-resource/v1/mcp", m.ResourceMetadataURL())
}
