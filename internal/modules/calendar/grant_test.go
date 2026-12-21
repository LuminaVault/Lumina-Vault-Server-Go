package calendar_test

import (
	"context"
	"lumina/internal/modules/calendar"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const (
	urlCalendar  = "https://www.googleapis.com/auth/calendar.events"
	urlGmail     = "https://www.googleapis.com/auth/gmail.readonly"
	urlDrive     = "https://www.googleapis.com/auth/drive.file"
	mailFull     = "https://mail.google.com/"
	calendarFull = "https://www.googleapis.com/auth/calendar"
	driveFull    = "https://www.googleapis.com/auth/drive"
	identity     = "openid https://www.googleapis.com/auth/userinfo.email"
)

// answer is what Google returns from the next code exchange. An empty email is
// a token response without an id_token.
func (v env) answer(email, scope string) {
	v.t.Helper()
	body := `{"access_token":"at-new","refresh_token":"rt-new","expires_in":3600,"scope":"` + scope + `"`
	if email != "" {
		body += `,"id_token":"` + idToken(email) + `"`
	}
	v.google.set(func(s *stubGoogle) {
		s.token = func(url.Values) (int, string) { return http.StatusOK, body + "}" }
	})
}

func (v env) start(u uuid.UUID, p calendar.Purpose) url.Values {
	v.t.Helper()
	raw, err := v.g.Start(context.Background(), u, nil, p)
	require.NoError(v.t, err)
	parsed, err := url.Parse(raw)
	require.NoError(v.t, err)
	return parsed.Query()
}

// link runs a whole connect and returns the redirect's query.
func (v env) link(u uuid.UUID, p calendar.Purpose, email, scope string) string {
	v.t.Helper()
	v.answer(email, scope)
	loc := v.callback(url.Values{"state": {v.start(u, p).Get("state")}, "code": {"c"}})
	_, query, _ := strings.Cut(loc, "?")
	return query
}

func (v env) scopes(u uuid.UUID) []string {
	v.t.Helper()
	a, ok := v.readAccount(u)
	require.True(v.t, ok)
	return strings.Fields(a.scope)
}

// wholeRow is every column, so a refused connect can be shown to touch none.
func (v env) wholeRow(u uuid.UUID) string {
	v.t.Helper()
	var row string
	require.NoError(v.t, v.pool.QueryRow(context.Background(), `SELECT to_jsonb(a)::text FROM calendar_accounts a WHERE tenant_id = $1`, u).Scan(&row))
	return row
}

func TestGoogleGrantRules(t *testing.T) {
	pool := startDB(t)
	for _, tc := range []struct {
		name string
		run  func(*testing.T, env)
	}{
		{"another account is refused when Drive is involved", testAccountMismatch},
		{"after disconnecting drive another account connects", testSwapAfterDisconnect},
		{"the same account in another letter case connects", testSameAccountCase},
		{"an unknown email connects as before", testUnknownEmail},
		{"calendar and gmail still replace the account", testSwapWithoutDrive},
		{"an unreadable row stores nothing", testUnreadableRow},
		{"the drive connect hints at the stored account", testLoginHint},
		{"a disconnected product stays disconnected", testDroppedScopeStays},
		{"adding a product keeps the others", testAddKeepsOthers},
		{"a first connect stores only what it asked for", testFirstConnectScope},
	} {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, newEnv(t, pool, opts{})) })
	}
}

func testAccountMismatch(t *testing.T, v env) {
	for _, c := range []struct {
		name, scope, status string
		purpose             calendar.Purpose
	}{
		{"calendar, then drive", scopeCalendar, "connected", calendar.PurposeDrive},
		{"gmail, then drive", scopeGmail, "connected", calendar.PurposeDrive},
		{"drive, then calendar", scopeDrive, "connected", calendar.PurposeCalendar},
		{"drive, then gmail", scopeDrive, "connected", calendar.PurposeGmail},
		{"drive, then drive", scopeDrive, "connected", calendar.PurposeDrive},
		{"broader drive scope, then calendar", driveFull + " openid email", "connected", calendar.PurposeCalendar},
		{"drive needing a reconnect, then drive", scopeDrive, "needs_reauth", calendar.PurposeDrive},
	} {
		u := v.user("trial")
		v.account(u, c.scope, c.status, "rt-old", "at-old", time.Now().Add(time.Hour))
		v.exec(`UPDATE calendar_accounts SET sync_token = 'tok' WHERE tenant_id = $1`, u)
		before := v.wholeRow(u)
		require.Equal(t, "status=error&reason=account_mismatch", v.link(u, c.purpose, "other@gmail.test", scopeAll3), c.name)
		require.Equal(t, before, v.wholeRow(u), c.name)
	}
	require.Empty(t, v.google.revoked, "another user may rely on the refused account's grant")
	require.Empty(t, v.google.bearers, "nothing is synced")

	// A web page gets the same word.
	u := v.user("trial")
	v.account(u, scopeCalendar, "connected", "r", "a", time.Now().Add(time.Hour))
	page := "https://app.luminavault.fyi/settings"
	raw, err := v.g.Start(context.Background(), u, &page, calendar.PurposeDrive)
	require.NoError(t, err)
	authorize, err := url.Parse(raw)
	require.NoError(t, err)
	v.answer("other@gmail.test", scopeDrive)
	require.Equal(t, page+"?status=error&reason=account_mismatch",
		v.callback(url.Values{"state": {authorize.Query().Get("state")}, "code": {"c"}}))
}

func testSwapAfterDisconnect(t *testing.T, v env) {
	u := v.user("trial")
	require.Equal(t, "status=ok", v.link(u, calendar.PurposeDrive, "me@gmail.test", scopeDrive))
	require.Equal(t, "status=error&reason=account_mismatch", v.link(u, calendar.PurposeDrive, "other@gmail.test", scopeDrive))
	require.NoError(t, v.g.DisconnectDrive(context.Background(), u))
	require.Equal(t, "status=ok", v.link(u, calendar.PurposeDrive, "other@gmail.test", scopeDrive))
	a, _ := v.readAccount(u)
	require.Equal(t, "other@gmail.test", a.email)
}

func testSameAccountCase(t *testing.T, v env) {
	u := v.user("trial")
	v.account(u, scopeCalendar, "connected", "r", "a", time.Now().Add(time.Hour))
	require.Equal(t, "status=ok", v.link(u, calendar.PurposeDrive, "Me@Gmail.TEST", scopeCalendar+" "+urlDrive))
	require.Subset(t, v.scopes(u), []string{urlCalendar, urlDrive})
	require.Equal(t, "status=ok", v.link(u, calendar.PurposeCalendar, "me@gmail.test", scopeCalendar+" "+urlDrive))
}

func testUnknownEmail(t *testing.T, v env) {
	for name, stored := range map[string]any{"no row email": nil, "an empty row email": ""} {
		u := v.user("trial")
		v.account(u, scopeCalendar, "connected", "r", "a", time.Now().Add(time.Hour))
		v.exec(`UPDATE calendar_accounts SET account_email = $2 WHERE tenant_id = $1`, u, stored)
		require.Equal(t, "status=ok", v.link(u, calendar.PurposeDrive, "other@gmail.test", scopeCalendar+" "+urlDrive), name)
		require.Subset(t, v.scopes(u), []string{urlCalendar, urlDrive}, name)
	}
	u := v.user("trial")
	v.account(u, scopeDrive, "connected", "r", "a", time.Now().Add(time.Hour))
	require.Equal(t, "status=ok", v.link(u, calendar.PurposeGmail, "", scopeGmail+" "+urlDrive), "no id_token")
	require.Subset(t, v.scopes(u), []string{urlGmail, urlDrive})
}

func testSwapWithoutDrive(t *testing.T, v env) {
	u := v.user("trial")
	v.account(u, scopeCalendar, "connected", "rt-old", "at-old", time.Now().Add(time.Hour))
	require.Equal(t, "status=ok", v.link(u, calendar.PurposeGmail, "other@gmail.test", scopeGmail))
	a, _ := v.readAccount(u)
	require.Equal(t, "other@gmail.test", a.email)
	require.Equal(t, "rt-new", a.refresh)
	require.Equal(t, "at-new", a.access)
	require.Equal(t, scopeGmail, a.scope)

	// The row's scopes were the other account's, so they don't vouch for these.
	require.Equal(t, "status=ok", v.link(u, calendar.PurposeCalendar, "third@gmail.test", scopeBoth))
	require.Equal(t, []string{"openid", urlCalendar, "email"}, v.scopes(u))
}

// Without the row there is no telling whose account it is, or what is in it.
func testUnreadableRow(t *testing.T, v env) {
	u := v.user("trial")
	v.account(u, scopeDrive, "connected", "r", "a", time.Now().Add(time.Hour))
	before := v.wholeRow(u)
	v.answer("other@gmail.test", scopeCalendar)
	state := v.start(u, calendar.PurposeCalendar).Get("state")
	v.exec(`ALTER TABLE calendar_accounts RENAME COLUMN window_start TO hidden`)
	loc := v.callback(url.Values{"state": {state}, "code": {"c"}})
	v.exec(`ALTER TABLE calendar_accounts RENAME COLUMN hidden TO window_start`)
	require.Equal(t, "luminavault://oauth/google-calendar?status=error&reason=exchange_failed", loc)
	require.Equal(t, before, v.wholeRow(u))
}

func testLoginHint(t *testing.T, v env) {
	u := v.user("trial")
	require.False(t, v.start(u, calendar.PurposeDrive).Has("login_hint"), "no row")
	v.account(u, scopeCalendar, "connected", "r", "a", time.Now().Add(time.Hour))
	v.exec(`UPDATE calendar_accounts SET account_email = 'me+x&y@gmail.test' WHERE tenant_id = $1`, u)
	q := v.start(u, calendar.PurposeDrive)
	require.Equal(t, "me+x&y@gmail.test", q.Get("login_hint"))
	require.Equal(t, scopeDrive, q.Get("scope"))
	for _, p := range []calendar.Purpose{calendar.PurposeCalendar, calendar.PurposeGmail} {
		require.False(t, v.start(u, p).Has("login_hint"), "as before")
	}
	v.exec(`UPDATE calendar_accounts SET account_email = NULL WHERE tenant_id = $1`, u)
	require.False(t, v.start(u, calendar.PurposeDrive).Has("login_hint"), "no email")
}

// Google keeps the grant after a local disconnect and returns all of it.
func testDroppedScopeStays(t *testing.T, v env) {
	ctx := context.Background()
	everything := identity + " " + urlCalendar + " " + calendarFull + " " + urlGmail + " " + mailFull + " " + urlDrive + " " + driveFull
	disconnect := map[calendar.Purpose]func(context.Context, uuid.UUID) error{
		calendar.PurposeCalendar: v.g.Disconnect, calendar.PurposeGmail: v.g.DisconnectGmail, calendar.PurposeDrive: v.g.DisconnectDrive,
	}
	family := map[calendar.Purpose][]string{
		calendar.PurposeCalendar: {urlCalendar, calendarFull}, calendar.PurposeGmail: {urlGmail, mailFull}, calendar.PurposeDrive: {urlDrive, driveFull},
	}
	for dropped := range family {
		for connected := range family {
			if dropped == connected {
				continue
			}
			u := v.user("trial")
			v.account(u, scopeAll3, "connected", "r", "a", time.Now().Add(time.Hour))
			require.NoError(t, disconnect[dropped](ctx, u))
			require.Equal(t, "status=ok", v.link(u, connected, "me@gmail.test", everything))
			got := v.scopes(u)
			for p, scopes := range family {
				if p == dropped {
					for _, s := range scopes {
						require.NotContains(t, got, s, "dropped %d, connected %d", dropped, connected)
					}
					continue
				}
				require.Subset(t, got, scopes, "dropped %d, connected %d", dropped, connected)
			}
			require.Subset(t, got, strings.Fields(identity))

			// Asking for it is what brings it back.
			require.Equal(t, "status=ok", v.link(u, dropped, "me@gmail.test", everything))
			require.ElementsMatch(t, strings.Fields(everything), v.scopes(u))
		}
	}
}

func testAddKeepsOthers(t *testing.T, v env) {
	u := v.user("trial")
	require.Equal(t, "status=ok", v.link(u, calendar.PurposeCalendar, "me@gmail.test", scopeCalendar))
	require.Equal(t, "status=ok", v.link(u, calendar.PurposeGmail, "me@gmail.test", scopeBoth))
	require.Equal(t, "status=ok", v.link(u, calendar.PurposeDrive, "me@gmail.test", scopeAll3))
	a, _ := v.readAccount(u)
	require.Equal(t, scopeAll3, a.scope)

	// The user left the Drive box empty: still ok, and Drive is not connected.
	w := v.user("trial")
	v.account(w, scopeCalendar, "connected", "r", "a", time.Now().Add(time.Hour))
	require.Equal(t, "status=ok", v.link(w, calendar.PurposeDrive, "me@gmail.test", scopeBoth))
	require.Equal(t, []string{"openid", urlCalendar, "email"}, v.scopes(w))
}

func testFirstConnectScope(t *testing.T, v env) {
	for p, want := range map[calendar.Purpose]string{
		calendar.PurposeCalendar: urlCalendar, calendar.PurposeGmail: urlGmail, calendar.PurposeDrive: urlDrive,
	} {
		u := v.user("trial")
		require.Equal(t, "status=ok", v.link(u, p, "me@gmail.test", scopeAll3))
		require.Equal(t, []string{"openid", want, "email"}, v.scopes(u))
	}
	// Nothing left is not the same as Google leaving the scope out.
	u := v.user("trial")
	require.Equal(t, "status=ok", v.link(u, calendar.PurposeDrive, "me@gmail.test", urlGmail))
	require.Empty(t, v.scopes(u))
}
