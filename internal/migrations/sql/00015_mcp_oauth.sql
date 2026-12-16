-- go-only: OAuth 2.1 sign-in for /v1/mcp (docs/mcp-oauth.md), so ChatGPT,
-- Gemini and Claude can connect without a pasted key.
--
-- An approval becomes an ordinary agent_connections row: the same grants, the
-- same Settings list, the same revoke. These tables hold only what OAuth adds
-- around it. Codes and tokens are stored as SHA-256 hashes.
-- +goose Up
-- Registered by the client itself (RFC 7591): public, PKCE only, no secret.
CREATE TABLE IF NOT EXISTS mcp_oauth_clients (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    redirect_uris TEXT[] NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- One authorization the user has not answered yet. binding_hash ties it to the
-- browser that started it; user_id to the account that first opened it.
CREATE TABLE IF NOT EXISTS mcp_oauth_requests (
    id UUID PRIMARY KEY,
    client_id TEXT NOT NULL REFERENCES mcp_oauth_clients(id) ON DELETE CASCADE,
    user_id UUID REFERENCES users(id) ON DELETE CASCADE,
    redirect_uri TEXT NOT NULL,
    state TEXT,
    code_challenge TEXT NOT NULL,
    binding_hash BYTEA NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    consumed_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS mcp_oauth_requests_expires_idx ON mcp_oauth_requests (expires_at);

-- What the user approved, waiting to be exchanged once. connection_id is set
-- by the exchange, so a replayed code can end the connection it made.
CREATE TABLE IF NOT EXISTS mcp_oauth_codes (
    code_hash BYTEA PRIMARY KEY,
    client_id TEXT NOT NULL REFERENCES mcp_oauth_clients(id) ON DELETE CASCADE,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    redirect_uri TEXT NOT NULL,
    code_challenge TEXT NOT NULL,
    name TEXT NOT NULL,
    access TEXT NOT NULL CHECK (access IN ('read', 'read_write')),
    allow_personal_data BOOLEAN NOT NULL,
    connected_app_grants TEXT[] NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    consumed_at TIMESTAMPTZ,
    connection_id UUID REFERENCES agent_connections(id) ON DELETE SET NULL
);
CREATE INDEX IF NOT EXISTS mcp_oauth_codes_expires_idx ON mcp_oauth_codes (expires_at);

-- The one live access token of a connection; a refresh replaces it.
CREATE TABLE IF NOT EXISTS mcp_oauth_tokens (
    connection_id UUID PRIMARY KEY REFERENCES agent_connections(id) ON DELETE CASCADE,
    client_id TEXT NOT NULL REFERENCES mcp_oauth_clients(id) ON DELETE CASCADE,
    access_hash BYTEA NOT NULL UNIQUE,
    access_expires_at TIMESTAMPTZ NOT NULL
);

-- Spent refresh tokens stay until they expire, so a replay is recognised.
CREATE TABLE IF NOT EXISTS mcp_oauth_refresh_tokens (
    token_hash BYTEA PRIMARY KEY,
    connection_id UUID NOT NULL REFERENCES agent_connections(id) ON DELETE CASCADE,
    expires_at TIMESTAMPTZ NOT NULL,
    consumed_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS mcp_oauth_refresh_tokens_connection_idx ON mcp_oauth_refresh_tokens (connection_id);

-- +goose Down
DROP TABLE IF EXISTS mcp_oauth_refresh_tokens;
DROP TABLE IF EXISTS mcp_oauth_tokens;
DROP TABLE IF EXISTS mcp_oauth_codes;
DROP TABLE IF EXISTS mcp_oauth_requests;
DROP TABLE IF EXISTS mcp_oauth_clients;
