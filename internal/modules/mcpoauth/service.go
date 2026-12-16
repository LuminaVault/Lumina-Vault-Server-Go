// Package mcpoauth is OAuth 2.1 sign-in for /v1/mcp, the flow the MCP
// authorization spec asks of a remote server (docs/mcp-oauth.md). A client
// registers itself, the user approves it on the web app's consent page, and
// the approval becomes an agent connection: the same grants as a pasted key,
// listed and revoked in the same Settings page. Ported from Aaru's
// internal/oauth.
//
// An access token is an agent key (mcp.OAuthTokenPrefix), never a session: it
// opens /v1/mcp and nothing else. Codes and tokens are stored hashed and never
// logged.
package mcpoauth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"lumina/internal/modules/mcp"
	"lumina/internal/swiftstr"
	"lumina/internal/wire"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	accessLifetime  = time.Hour
	refreshLifetime = 30 * 24 * time.Hour
	requestLifetime = 10 * time.Minute
	codeLifetime    = time.Minute
	// refreshGrace is how long a spent refresh token is refused without ending
	// the connection: a client may refresh twice at once.
	refreshGrace = 30 * time.Second

	clientPrefix  = "lv_oc_"
	refreshPrefix = "lv_ort_"

	maxNameLen  = 60
	maxStateLen = 4 << 10
	defaultName = "MCP client"
)

// App is a connected app the user may grant.
type App struct{ ID, Name string }

// service is the protocol. Its routes are in module.go.
type service struct {
	store *store
	// issuer is this API's public base URL and web the web app's, neither with
	// a trailing slash.
	issuer string
	web    string
	apps   []App
	now    func() time.Time
}

// protocolError is an OAuth error as RFC 6749 §5.2 shapes it. Both fields are
// safe to show the client.
type protocolError struct {
	status      int
	code        string
	description string
}

func (e *protocolError) Error() string { return e.code + ": " + e.description }

func badRequest(code, description string) *protocolError {
	return &protocolError{status: http.StatusBadRequest, code: code, description: description}
}

func (s *service) resource() string { return s.issuer + "/v1/mcp" }

const resourceMetadataPath = "/.well-known/oauth-protected-resource/v1/mcp"

const (
	scopeRead    = "vault:read"
	scopeWrite   = "vault:write"
	scopeOffline = "offline_access"
)

var supportedScopes = []string{scopeRead, scopeWrite, scopeOffline}

// protectedResource is RFC 9728's document.
func (s *service) protectedResource() map[string]any {
	return map[string]any{
		"resource":                 s.resource(),
		"resource_name":            "LuminaVault",
		"authorization_servers":    []string{s.issuer},
		"scopes_supported":         supportedScopes,
		"bearer_methods_supported": []string{"header"},
	}
}

// authorizationServer is RFC 8414's document.
func (s *service) authorizationServer() map[string]any {
	return map[string]any{
		"issuer":                                         s.issuer,
		"authorization_endpoint":                         s.issuer + authorizePath,
		"token_endpoint":                                 s.issuer + tokenPath,
		"registration_endpoint":                          s.issuer + registerPath,
		"revocation_endpoint":                            s.issuer + revokePath,
		"response_types_supported":                       []string{"code"},
		"response_modes_supported":                       []string{"query"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"revocation_endpoint_auth_methods_supported":     []string{"none"},
		"scopes_supported":                               supportedScopes,
		"authorization_response_iss_parameter_supported": true, // RFC 9207; ChatGPT asks for it
	}
}

// registration is the client metadata (RFC 7591) this server reads.
type registration struct {
	ClientName   *string  `json:"client_name"`
	RedirectURIs []string `json:"redirect_uris"`
}

// register adds a public client. Whatever authentication method it asked for,
// it gets "none", which RFC 7591 allows and the response says: PKCE protects
// the code.
func (s *service) register(ctx context.Context, in registration) (map[string]any, error) {
	if n := len(in.RedirectURIs); n == 0 || n > 10 || !allAcceptable(in.RedirectURIs) {
		return nil, badRequest("invalid_redirect_uri", "Redirect URIs must be https, or http on localhost, without a fragment.")
	}
	name := ""
	if in.ClientName != nil {
		name = cleanName(*in.ClientName)
	}
	if name == "" {
		name = defaultName
	}
	random, _, err := newSecret(clientPrefix)
	if err != nil {
		return nil, err
	}
	c := client{id: random, name: name, redirectURIs: in.RedirectURIs, createdAt: s.now()}
	if err := s.store.createClient(ctx, c); err != nil {
		return nil, err
	}
	return map[string]any{
		"client_id":                  c.id,
		"client_name":                c.name,
		"redirect_uris":              c.redirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
		"client_id_issued_at":        c.createdAt.Unix(),
	}, nil
}

func allAcceptable(uris []string) bool {
	return !slices.ContainsFunc(uris, func(u string) bool { return !acceptableRedirect(u) })
}

// cleanName is a client's own name, safe to show on the consent page: no
// control or invisible formatting characters, trimmed, at most maxNameLen.
func cleanName(raw string) string {
	visible := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == unicode.ReplacementChar {
			return -1
		}
		return r
	}, strings.ToValidUTF8(raw, ""))
	chars := swiftstr.Characters(strings.TrimSpace(visible))
	if len(chars) > maxNameLen {
		chars = chars[:maxNameLen]
	}
	return strings.TrimSpace(strings.Join(chars, ""))
}

// authorization is what the authorize endpoint answers: refuse, shown here, or
// consent, the web app's page, with the binding for this browser.
//
// A malformed request is refused here too, although RFC 6749 §4.1.2.1 sends
// those errors back to the client. Anyone can register any address, so doing
// that would let a link to this API open any site with no click in between
// (RFC 9700 §4.11.2). Only an answered request goes back.
type authorization struct {
	refuse  string
	consent string
	binding string
	request uuid.UUID
}

func (s *service) authorize(ctx context.Context, query map[string]string) (authorization, error) {
	c, err := s.store.client(ctx, query["client_id"])
	if err != nil {
		return authorization{}, err
	}
	if c == nil {
		return authorization{refuse: "This app is not registered with LuminaVault. Remove it in the app you came from and connect it again."}, nil
	}
	back := query["redirect_uri"]
	if !matchesRegistered(back, c.redirectURIs) {
		return authorization{refuse: "This app's return address does not match the one it registered."}, nil
	}
	refuse := func(code, description string) (authorization, error) {
		return authorization{refuse: description + " (" + code + ")"}, nil
	}
	state, hasState := query["state"]
	if len(state) > maxStateLen {
		return refuse("invalid_request", "The state is too long.")
	}
	if query["response_type"] != "code" {
		return refuse("unsupported_response_type", "Only the code flow is supported.")
	}
	challenge := query["code_challenge"]
	if query["code_challenge_method"] != "S256" || len(challenge) != base64.RawURLEncoding.EncodedLen(sha256.Size) {
		return refuse("invalid_request", "PKCE with S256 is required.")
	}
	if r, ok := query["resource"]; ok && !s.isResource(r) {
		return refuse("invalid_target", "LuminaVault's MCP endpoint is "+s.resource()+".")
	}
	binding, bindingHash, err := newSecret("")
	if err != nil {
		return authorization{}, err
	}
	now := s.now()
	r := request{
		id: uuid.New(), clientID: c.id, redirectURI: back, codeChallenge: challenge,
		bindingHash: bindingHash, expiresAt: now.Add(requestLifetime),
	}
	if hasState {
		r.state = &state
	}
	if err := s.store.createRequest(ctx, r, now); err != nil {
		return authorization{}, err
	}
	return authorization{consent: s.web + "/oauth/consent?request=" + r.id.String(), binding: binding, request: r.id}, nil
}

func (s *service) isResource(r string) bool { return strings.TrimSuffix(r, "/") == s.resource() }

// What the consent API answers when a request cannot be opened. The web app
// has a sentence for each.
var (
	errRequestGone  = wire.NewError(http.StatusNotFound, "oauth_request_expired")
	errWrongBrowser = wire.NewError(http.StatusForbidden, "oauth_request_wrong_browser")
	errWrongAccount = wire.NewError(http.StatusForbidden, "oauth_request_wrong_account")
)

// opens checks that this browser and this account may see and answer a
// request: the browser that started it, and the first account that opened it.
func opens(user uuid.UUID, binding string) func(*request) error {
	return func(r *request) error {
		if r == nil {
			return errRequestGone
		}
		if binding == "" || !bytes.Equal(hash(binding), r.bindingHash) {
			return errWrongBrowser
		}
		if r.userID != nil && *r.userID != user {
			return errWrongAccount
		}
		return nil
	}
}

// pending is the request for the consent page. Opening it ties it to user.
func (s *service) pending(ctx context.Context, id, user uuid.UUID, binding string) (*request, error) {
	var out *request
	err := s.store.openRequest(ctx, id, s.now(), opens(user, binding), func(tx pgx.Tx, r *request) error {
		out = r
		return stampUser(ctx, tx, r.id, user)
	})
	return out, err
}

// approve answers yes and returns where to send the browser: the client's own
// address, with a one-minute code.
func (s *service) approve(ctx context.Context, id, user uuid.UUID, binding string, a approval) (string, error) {
	secret, secretHash, err := newSecret("")
	if err != nil {
		return "", err
	}
	now, back := s.now(), ""
	err = s.store.openRequest(ctx, id, now, opens(user, binding), func(tx pgx.Tx, r *request) error {
		if a.name == "" {
			a.name = r.clientName
		}
		if err := consumeRequest(ctx, tx, r.id, user, now); err != nil {
			return err
		}
		back = redirectURL(r.redirectURI, map[string]string{"code": secret, "state": deref(r.state), "iss": s.issuer})
		return createCode(ctx, tx, secretHash, code{
			approval: a, clientID: r.clientID, userID: user, redirectURI: r.redirectURI, codeChallenge: r.codeChallenge,
		}, now.Add(codeLifetime))
	})
	return back, err
}

// deny answers no, at the client's own address.
func (s *service) deny(ctx context.Context, id, user uuid.UUID, binding string) (string, error) {
	now, back := s.now(), ""
	err := s.store.openRequest(ctx, id, now, opens(user, binding), func(tx pgx.Tx, r *request) error {
		back = redirectURL(r.redirectURI, map[string]string{
			"error": "access_denied", "error_description": "The user said no.", "state": deref(r.state), "iss": s.issuer,
		})
		return consumeRequest(ctx, tx, r.id, user, now)
	})
	return back, err
}

// token is the token endpoint.
func (s *service) token(ctx context.Context, form map[string]string) (map[string]any, error) {
	switch form["grant_type"] {
	case "authorization_code":
		return s.exchange(ctx, form)
	case "refresh_token":
		return s.refresh(ctx, form)
	case "":
		return nil, badRequest("invalid_request", "grant_type is required.")
	}
	return nil, badRequest("unsupported_grant_type", "Use authorization_code or refresh_token.")
}

func (s *service) exchange(ctx context.Context, form map[string]string) (map[string]any, error) {
	if form["code"] == "" || form["code_verifier"] == "" || form["client_id"] == "" {
		return nil, badRequest("invalid_request", "code, code_verifier and client_id are required.")
	}
	access, refresh, tokens, err := s.newTokens()
	if err != nil {
		return nil, err
	}
	granted, err := s.store.exchange(ctx, hash(form["code"]), s.now(), func(c code) bool {
		if c.clientID != form["client_id"] || challengeFor(form["code_verifier"]) != c.codeChallenge {
			return false
		}
		if back, ok := form["redirect_uri"]; ok && back != c.redirectURI {
			return false
		}
		r, ok := form["resource"]
		return !ok || s.isResource(r)
	}, tokens)
	if err != nil {
		return nil, err
	}
	if granted == nil {
		return nil, badRequest("invalid_grant", "The code is invalid, used or expired.")
	}
	return tokenResponse(access, refresh, granted.access), nil
}

func (s *service) refresh(ctx context.Context, form map[string]string) (map[string]any, error) {
	if form["refresh_token"] == "" || form["client_id"] == "" {
		return nil, badRequest("invalid_request", "refresh_token and client_id are required.")
	}
	if r, ok := form["resource"]; ok && !s.isResource(r) {
		return nil, badRequest("invalid_target", "LuminaVault's MCP endpoint is "+s.resource()+".")
	}
	access, refresh, tokens, err := s.newTokens()
	if err != nil {
		return nil, err
	}
	granted, err := s.store.rotate(ctx, hash(form["refresh_token"]), form["client_id"], s.now(), refreshGrace, tokens)
	if err != nil {
		return nil, err
	}
	if granted == "" {
		return nil, badRequest("invalid_grant", "Connect LuminaVault again.")
	}
	return tokenResponse(access, refresh, granted), nil
}

// revoke is RFC 7009: an unknown token is not an error.
func (s *service) revoke(ctx context.Context, form map[string]string) error {
	if form["token"] == "" {
		return badRequest("invalid_request", "token is required.")
	}
	return s.store.revoke(ctx, hash(form["token"]), form["client_id"])
}

func (s *service) newTokens() (access, refresh string, out issued, err error) {
	if access, out.accessHash, err = newSecret(mcp.OAuthTokenPrefix); err != nil {
		return "", "", issued{}, err
	}
	if refresh, out.refreshHash, err = newSecret(refreshPrefix); err != nil {
		return "", "", issued{}, err
	}
	now := s.now()
	out.accessExpiresAt, out.refreshExpiresAt = now.Add(accessLifetime), now.Add(refreshLifetime)
	return access, refresh, out, nil
}

func tokenResponse(access, refresh, granted string) map[string]any {
	scopes := []string{scopeRead}
	if granted == mcp.AccessReadWrite {
		scopes = append(scopes, scopeWrite)
	}
	return map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(accessLifetime.Seconds()),
		"refresh_token": refresh,
		"scope":         strings.Join(append(scopes, scopeOffline), " "),
	}
}

// kindForClientName is which of the app's four client kinds a client is. The
// set is closed: installed iOS apps cannot read a fifth.
func kindForClientName(name string) string {
	name = strings.ToLower(name)
	switch {
	case strings.Contains(name, "claude code"):
		return mcp.KindClaudeCode
	case strings.Contains(name, "codex"):
		return mcp.KindCodex
	case strings.Contains(name, "hermes"):
		return mcp.KindHermes
	}
	return mcp.KindOther
}

// challengeFor is base64url(SHA-256(verifier)), RFC 7636 §4.2.
func challengeFor(verifier string) string {
	return base64.RawURLEncoding.EncodeToString(hash(verifier))
}

func hash(secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return sum[:]
}

// newSecret is prefix plus 32 random bytes in base64url, and its hash.
func newSecret(prefix string) (string, []byte, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, err
	}
	secret := prefix + base64.RawURLEncoding.EncodeToString(raw)
	return secret, hash(secret), nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
