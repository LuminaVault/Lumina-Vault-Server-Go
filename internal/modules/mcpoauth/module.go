package mcpoauth

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"lumina/internal/auth"
	"lumina/internal/httpserver"
	"lumina/internal/modules/mcp"
	"lumina/internal/ratelimit"
	"lumina/internal/swiftstr"
	"lumina/internal/wire"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v5"
)

const (
	registerPath  = "/oauth/register"
	authorizePath = "/oauth/authorize"
	tokenPath     = "/oauth/token" //nolint:gosec // a route, not a credential
	revokePath    = "/oauth/revoke"
	requestsPath  = "/v1/oauth/requests/"

	serverMetadataPath   = "/.well-known/oauth-authorization-server"
	resourceMetadataRoot = "/.well-known/oauth-protected-resource"

	// bindingCookie ties a request to the browser that started it. Its path is
	// that one request's, so two sign-ins at once do not overwrite each other.
	bindingCookie = "lv_oauth"

	// maxBody is what registration, token and revoke read.
	maxBody = 16 << 10
)

// Limits. Registering and exchanging are done by the client's own servers, so
// many users share an address there; authorize is the user's browser.
var (
	registerByIP  = ratelimit.Policy{Name: "mcpOAuthRegisterByIP", Max: 100, Window: time.Hour}
	authorizeByIP = ratelimit.Policy{Name: "mcpOAuthAuthorizeByIP", Max: 60, Window: time.Minute}
	tokenByIP     = ratelimit.Policy{Name: "mcpOAuthTokenByIP", Max: 600, Window: time.Minute}
	consentByUser = ratelimit.Policy{Name: "mcpOAuthConsentByUser", Max: 60, Window: time.Minute}
)

// Options are the module's dependencies.
type Options struct {
	Pool        *pgxpool.Pool
	Connections *mcp.Connections
	Limits      *ratelimit.Store
	// PublicBaseURL is this API's public origin: the issuer.
	PublicBaseURL string
	// WebAppURL is the web app's origin, which serves /oauth/consent.
	WebAppURL string
	// Apps are the connected apps a user may grant. Empty when that is off.
	Apps []App
	// Now is the clock. Nil means time.Now.
	Now func() time.Time
	// Log is where unexpected failures go. Nil means slog.Default().
	Log *slog.Logger
}

// Module is the OAuth endpoints and the consent API.
type Module struct {
	svc    *service
	limits *ratelimit.Store
	secure bool
	log    *slog.Logger
}

// New returns the module, or an error naming the base URL that is missing or
// is not a plain origin.
func New(opt Options) (*Module, error) {
	issuer, err := origin(opt.PublicBaseURL)
	if err != nil {
		return nil, fmt.Errorf("MCP_PUBLIC_BASE_URL: %w", err)
	}
	web, err := origin(opt.WebAppURL)
	if err != nil {
		return nil, fmt.Errorf("WEB_APP_BASE_URL: %w", err)
	}
	log := opt.Log
	if log == nil {
		log = slog.Default().With("label", "lv.mcp-oauth")
	}
	m := &Module{
		svc: &service{
			store:  &store{pool: opt.Pool, conns: opt.Connections, log: log},
			issuer: issuer, web: web, apps: opt.Apps, now: opt.Now,
		},
		limits: opt.Limits, secure: strings.HasPrefix(issuer, "https://"), log: log,
	}
	if m.svc.now == nil {
		m.svc.now = time.Now
	}
	return m, nil
}

// origin is raw without its trailing slash, when it is scheme://host and
// nothing more.
func origin(raw string) (string, error) {
	raw = strings.TrimRight(raw, "/")
	if raw == "" {
		return "", errors.New("not set")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || raw != u.Scheme+"://"+u.Host {
		return "", errors.New("not an origin such as https://example.com")
	}
	return raw, nil
}

// ResourceMetadataURL is what /v1/mcp's 401 points at.
func (m *Module) ResourceMetadataURL() string { return m.svc.issuer + resourceMetadataPath }

// Register adds the routes. The shapes of the public ones are fixed by RFC
// 8414, 9728, 7591, 6749 and 7009. Clients call them from the browser too, so
// they answer any origin, without credentials. Only /v1/oauth/requests reads a
// session or the binding cookie, and it keeps the server's own CORS rules.
func (m *Module) Register(r httpserver.Router, authMW echo.MiddlewareFunc) {
	resource := func(c *echo.Context) error { return m.answer(c, http.StatusOK, m.svc.protectedResource()) }
	server := func(c *echo.Context) error { return m.answer(c, http.StatusOK, m.svc.authorizationServer()) }
	r.GET(resourceMetadataRoot, resource)
	r.GET(resourceMetadataPath, resource)
	r.GET(serverMetadataPath, server)
	r.POST(registerPath, m.respond(m.register, m.fail), m.limit(registerByIP, m.fail))
	r.POST(tokenPath, m.respond(m.token, m.fail), m.limit(tokenByIP, m.fail))
	r.POST(revokePath, m.respond(m.revoke, m.fail), m.limit(tokenByIP, m.fail))
	for _, path := range []string{resourceMetadataRoot, resourceMetadataPath, serverMetadataPath, registerPath, tokenPath, revokePath} {
		r.PublicCORS(path)
		r.OPTIONS(path, preflight)
	}
	r.GET(authorizePath, m.respond(m.authorize, refusePage), m.limit(authorizeByIP, refusePage))

	consent := []echo.MiddlewareFunc{authMW, ratelimit.Middleware(m.limits, consentByUser, ratelimit.UserOrIPKey)}
	r.GET(requestsPath+":id", m.show, consent...)
	r.POST(requestsPath+":id/approve", m.approve, consent...)
	r.POST(requestsPath+":id/deny", m.deny, consent...)
}

func allowAnyOrigin(h http.Header) {
	h.Set(echo.HeaderAccessControlAllowOrigin, "*")
	h.Set(echo.HeaderAccessControlAllowMethods, "GET, POST, OPTIONS")
	h.Set(echo.HeaderAccessControlAllowHeaders, "Authorization, Content-Type, MCP-Protocol-Version")
	h.Set(echo.HeaderAccessControlMaxAge, "86400")
}

func preflight(c *echo.Context) error {
	allowAnyOrigin(c.Response().Header())
	return c.NoContent(http.StatusNoContent)
}

// answer writes a public endpoint's JSON: no-store, readable from any origin.
func (m *Module) answer(c *echo.Context, status int, body any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	allowAnyOrigin(c.Response().Header())
	c.Response().Header().Set(echo.HeaderCacheControl, "no-store")
	return c.Blob(status, echo.MIMEApplicationJSON, raw)
}

// fail is an error as a client reads it: RFC 6749's JSON, from any origin.
func (m *Module) fail(c *echo.Context, e *protocolError) error {
	return m.answer(c, e.status, map[string]string{"error": e.code, "error_description": e.description})
}

// refusePage is an error as a person reads it: the authorize endpoint is
// opened in a browser, never fetched, so it takes no other origin.
func refusePage(c *echo.Context, e *protocolError) error {
	c.Response().Header().Set(echo.HeaderCacheControl, "no-store")
	return wire.Text(c, e.status, e.description)
}

// respond turns every failure of a public endpoint into what write makes of
// it. Anything unexpected is logged and stays vague.
func (m *Module) respond(next echo.HandlerFunc, write func(*echo.Context, *protocolError) error) echo.HandlerFunc {
	return func(c *echo.Context) error {
		err := next(c)
		if err == nil {
			return nil
		}
		var known *protocolError
		if errors.As(err, &known) {
			return write(c, known)
		}
		m.log.ErrorContext(c.Request().Context(), "oauth request failed", "path", c.Path(), "error", err)
		return write(c, &protocolError{status: http.StatusInternalServerError, code: "server_error", description: "Try again later."})
	}
}

// limit is ratelimit.Middleware by address, answering through write.
func (m *Module) limit(p ratelimit.Policy, write func(*echo.Context, *protocolError) error) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			if limited, retry := m.limits.Hit(p, ratelimit.IPOnlyKey(c)); limited {
				c.Response().Header().Set("Retry-After", strconv.Itoa(retry))
				return write(c, &protocolError{status: http.StatusTooManyRequests, code: "slow_down", description: "Too many requests. Try again later."})
			}
			return next(c)
		}
	}
}

func readBody(c *echo.Context) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(c.Request().Body, maxBody+1))
	if err != nil {
		return nil, badRequest("invalid_request", "The body could not be read.")
	}
	if len(raw) > maxBody {
		return nil, &protocolError{status: http.StatusRequestEntityTooLarge, code: "invalid_request", description: "The body is too large."}
	}
	return raw, nil
}

// form is a form-encoded body's fields. A repeated one is refused (RFC 6749 §3.2).
func form(c *echo.Context) (map[string]string, error) {
	raw, err := readBody(c)
	if err != nil {
		return nil, err
	}
	values, err := url.ParseQuery(string(raw))
	if err != nil {
		return nil, badRequest("invalid_request", "The body is not form encoded.")
	}
	return single(values)
}

func single(values url.Values) (map[string]string, error) {
	out := make(map[string]string, len(values))
	for name, v := range values {
		if len(v) > 1 {
			return nil, badRequest("invalid_request", "A parameter is repeated.")
		}
		out[name] = v[0]
	}
	return out, nil
}

func (m *Module) register(c *echo.Context) error {
	raw, err := readBody(c)
	if err != nil {
		return err
	}
	var in *registration
	if json.Unmarshal(raw, &in) != nil || in == nil {
		return badRequest("invalid_client_metadata", "The body is not JSON client metadata.")
	}
	out, err := m.svc.register(c.Request().Context(), *in)
	if err != nil {
		return err
	}
	return m.answer(c, http.StatusCreated, out)
}

func (m *Module) authorize(c *echo.Context) error {
	query, err := single(c.Request().URL.Query())
	if err != nil {
		return err
	}
	a, err := m.svc.authorize(c.Request().Context(), query)
	if err != nil {
		return err
	}
	h := c.Response().Header()
	h.Set(echo.HeaderCacheControl, "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	if a.refuse != "" {
		return wire.Text(c, http.StatusBadRequest, a.refuse)
	}
	c.SetCookie(&http.Cookie{ //nolint:gosec // Secure is off only when the API itself is plain http (local development)
		Name: bindingCookie, Value: a.binding, Path: requestsPath + a.request.String(),
		MaxAge: int(requestLifetime.Seconds()), HttpOnly: true, Secure: m.secure, SameSite: http.SameSiteLaxMode,
	})
	return c.Redirect(http.StatusFound, a.consent)
}

func (m *Module) token(c *echo.Context) error {
	fields, err := form(c)
	if err != nil {
		return err
	}
	out, err := m.svc.token(c.Request().Context(), fields)
	if err != nil {
		return err
	}
	return m.answer(c, http.StatusOK, out)
}

func (m *Module) revoke(c *echo.Context) error {
	fields, err := form(c)
	if err != nil {
		return err
	}
	if err := m.svc.revoke(c.Request().Context(), fields); err != nil {
		return err
	}
	return m.answer(c, http.StatusOK, struct{}{})
}

// The consent API (api/openapi.yaml, McpOAuthRequest).

type appDTO struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type requestDTO struct {
	ID           wire.UUID `json:"id"`
	ClientName   string    `json:"clientName"`
	RedirectHost string    `json:"redirectHost"`
	ExpiresAt    wire.Time `json:"expiresAt"`
	// ConnectedApps is empty when connected apps are off.
	ConnectedApps []appDTO `json:"connectedApps"`
}

// approveBody is the user's answer. Every grant left out is off.
type approveBody struct {
	Name               *string   `json:"name,omitempty"`
	Access             *string   `json:"access,omitempty"`
	AllowPersonalData  *bool     `json:"allowPersonalData,omitempty"`
	ConnectedAppGrants *[]string `json:"connectedAppGrants,omitempty"`
}

// consentCall is what every consent route needs: whose session, which request
// and this browser's proof that it started it.
func consentCall(c *echo.Context) (id, user uuid.UUID, binding string, err error) {
	user, ok := auth.Identity(c)
	if !ok {
		return uuid.Nil, uuid.Nil, "", auth.ErrUnauthorized
	}
	if id, err = uuid.Parse(c.Param("id")); err != nil || len(c.Param("id")) != 36 {
		return uuid.Nil, uuid.Nil, "", errRequestGone
	}
	if cookie, err := c.Request().Cookie(bindingCookie); err == nil {
		binding = cookie.Value
	}
	c.Response().Header().Set(echo.HeaderCacheControl, "no-store")
	return id, user, binding, nil
}

func (m *Module) show(c *echo.Context) error {
	id, user, binding, err := consentCall(c)
	if err != nil {
		return err
	}
	r, err := m.svc.pending(c.Request().Context(), id, user, binding)
	if err != nil {
		return err
	}
	apps := make([]appDTO, 0, len(m.svc.apps))
	for _, a := range m.svc.apps {
		apps = append(apps, appDTO(a))
	}
	return wire.JSON(c, http.StatusOK, requestDTO{
		ID: wire.UUID{UUID: r.id}, ClientName: r.clientName, RedirectHost: redirectHost(r.redirectURI),
		ExpiresAt: wire.Time{Time: r.expiresAt}, ConnectedApps: apps,
	})
}

func (m *Module) approve(c *echo.Context) error {
	id, user, binding, err := consentCall(c)
	if err != nil {
		return err
	}
	body, err := wire.Bind[approveBody](c)
	if err != nil {
		return err
	}
	a, err := m.approval(*body)
	if err != nil {
		return err
	}
	back, err := m.svc.approve(c.Request().Context(), id, user, binding, a)
	if err != nil {
		return err
	}
	return wire.JSON(c, http.StatusOK, map[string]string{"redirectTo": back})
}

// approval checks the answer before the request is spent on it.
func (m *Module) approval(body approveBody) (approval, error) {
	a := approval{access: mcp.AccessRead, connectedApps: []string{}}
	if body.Name != nil {
		a.name = swiftstr.TrimWhitespacesAndNewlines(*body.Name)
		if swiftstr.Count(a.name) > maxNameLen {
			return approval{}, wire.NewError(http.StatusBadRequest, "name_too_long")
		}
	}
	if body.Access != nil {
		if *body.Access != mcp.AccessRead && *body.Access != mcp.AccessReadWrite {
			return approval{}, wire.NewError(http.StatusBadRequest, "invalid_access")
		}
		a.access = *body.Access
	}
	a.allowPersonalData = body.AllowPersonalData != nil && *body.AllowPersonalData
	if body.ConnectedAppGrants != nil {
		for _, id := range *body.ConnectedAppGrants {
			if !slices.ContainsFunc(m.svc.apps, func(app App) bool { return app.ID == id }) {
				return approval{}, wire.NewError(http.StatusBadRequest, "invalid_connected_app")
			}
			if !slices.Contains(a.connectedApps, id) {
				a.connectedApps = append(a.connectedApps, id)
			}
		}
	}
	return a, nil
}

func (m *Module) deny(c *echo.Context) error {
	id, user, binding, err := consentCall(c)
	if err != nil {
		return err
	}
	back, err := m.svc.deny(c.Request().Context(), id, user, binding)
	if err != nil {
		return err
	}
	return wire.JSON(c, http.StatusOK, map[string]string{"redirectTo": back})
}
