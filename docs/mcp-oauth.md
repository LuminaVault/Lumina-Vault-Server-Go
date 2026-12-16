# OAuth sign-in for /v1/mcp: operator notes

ChatGPT, Gemini, Claude and any other MCP client can connect to LuminaVault by
signing in, instead of with a pasted `lv_` key. The client finds the server
from `/v1/mcp`'s 401, registers itself, and sends the user to the web app's
consent page. The user's approval becomes an ordinary agent connection.

Code: `internal/modules/mcpoauth`, ported from Aaru's `internal/oauth`. Tables:
goose 00015 (`mcp_oauth_*`), go-only.

## Configuration

All keys are read in `internal/config/config.go`. Go only; Swift never had them.

| Key | Default | Meaning |
| --- | --- | --- |
| `MCP_OAUTH_ENABLED` | `false` | Master switch. Read with `strings.EqualFold(v, "true")`. |
| `WEB_APP_BASE_URL` | empty | The web app's origin, which serves `/oauth/consent`. |
| `MCP_PUBLIC_BASE_URL` | empty | This API's public origin: the issuer. Falls back to `INGESTION_PUBLIC_BASE_URL`. |
| `CORS_ALLOWED_ORIGINS` | see config | Must list the web app: the consent page calls this API with credentials. |

On with a base URL missing or not a plain origin, one warning is logged and
nothing is mounted.

**Turning it off** unmounts every route, drops the 401 challenge, and stops the
access tokens already issued. Their connections stay listed in Settings and work
again if it is turned back on. Pasted keys are not affected either way.

## Rules

- **An access token is an agent key, never a session.** It starts `lv_oat_`, so
  `/v1/mcp` treats it as a key and every other route refuses it.
  `mcp.Connections.byToken` resolves it through `mcp_oauth_tokens` to its
  `agent_connections` row; the grants are read from that row on every call, so a
  change or a revoke in Settings applies at once.
- **Every grant starts off**: changes, Health/Calendar/Reminders, and each
  connected app. The scopes a client asks for are ignored; the user decides.
- **`client_kind` stays one of the four old values.** The enum in
  LuminaVaultShared is closed, and a fifth value breaks the key list in
  installed iOS apps. ChatGPT, Gemini and Claude are `other`, told apart by name.
- **Only discovery, register, token and revoke take any browser origin**
  (`Router.PublicCORS`), with `*` and no credentials. `/v1/mcp` still refuses
  every request that carries an `Origin`.
- **A request belongs to one browser and one account.** The `lv_oauth` cookie
  proves the first, the first signed-in visit fixes the second.
- **Anyone can register with any name and address.** The consent page must show
  `redirectHost` beside the name. It is always lower case, so `cIaude.ai` cannot
  pass for `claude.ai`.
- **Nothing is sent back to an app before the user answers.** A malformed
  authorize request gets a plain text page, not RFC 6749's error redirect, which
  would make this API an open redirect (RFC 9700 §4.11.2).

## Lifetimes

| What | How long |
| --- | --- |
| Request waiting for an answer | 10 minutes, once |
| Code | 1 minute, once |
| Access token | 1 hour |
| Refresh token | 30 days, replaced on every use |

A code used twice, or a spent refresh token that comes back, ends the
connection. One exception: a spent refresh token that comes back within 30
seconds is refused and nothing else happens, because a client may refresh twice
at once. The cost: someone who steals a refresh token and uses it first keeps the
connection if its owner retries within those seconds. Each such refusal logs
`spent refresh token came back` with the connection id; revoking the connection
in Settings ends it.

Expired requests are purged when the next request starts, codes a day later. A
registration that never became a connection goes after 30 days, when the next app
registers. One that did is kept, even after the connection is revoked.

## Before many people use it

ChatGPT, Gemini and Claude call from their own servers, so all their users share
a few addresses. The per-address limits (`mcpOAuthTokenByIP`, and
`MCPAnonymousByIP` in front of `/v1/mcp`, 600 a minute each) then count them
together. Raise them or key them on the token if real users see 429.

## Not included

- Client ID Metadata Documents: clients register instead (RFC 7591).
- Custom URL schemes as redirect addresses: https, or http on localhost, only.
