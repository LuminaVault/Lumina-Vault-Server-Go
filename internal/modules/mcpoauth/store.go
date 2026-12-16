package mcpoauth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"lumina/internal/modules/mcp"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// client registered itself (RFC 7591).
type client struct {
	id           string
	name         string
	redirectURIs []string
	createdAt    time.Time
}

// request is one authorization the user has not answered yet.
type request struct {
	id            uuid.UUID
	clientID      string
	clientName    string
	userID        *uuid.UUID
	redirectURI   string
	state         *string
	codeChallenge string
	bindingHash   []byte
	expiresAt     time.Time
}

// approval is what the user chose on the consent page.
type approval struct {
	name              string
	access            string
	allowPersonalData bool
	connectedApps     []string
}

// code is an approval waiting to be exchanged.
type code struct {
	approval
	clientID      string
	clientName    string
	userID        uuid.UUID
	redirectURI   string
	codeChallenge string
}

const (
	// codeKeptFor is how long a code stays after it expires. One replayed
	// within it still ends the connection it made.
	codeKeptFor = 24 * time.Hour
	// unusedClientKeptFor is how long a registration stays that never became a
	// connection. Anyone can register, so those would pile up.
	unusedClientKeptFor = 30 * 24 * time.Hour
)

type store struct {
	pool  *pgxpool.Pool
	conns *mcp.Connections
	log   *slog.Logger
}

// createClient stores c and drops old registrations nothing was ever connected
// through. One with a connection stays, even a revoked one: the app may come
// back with the same id.
func (s *store) createClient(ctx context.Context, c client) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM mcp_oauth_clients c WHERE c.created_at < $1
		AND NOT EXISTS (SELECT 1 FROM mcp_oauth_tokens t WHERE t.client_id = c.id)
		AND NOT EXISTS (SELECT 1 FROM mcp_oauth_codes o WHERE o.client_id = c.id)
		AND NOT EXISTS (SELECT 1 FROM mcp_oauth_requests r WHERE r.client_id = c.id AND r.expires_at > $2)`,
		c.createdAt.Add(-unusedClientKeptFor), c.createdAt); err != nil {
		return fmt.Errorf("mcpoauth: purge clients: %w", err)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO mcp_oauth_clients (id, name, redirect_uris, created_at) VALUES ($1, $2, $3, $4)`,
		c.id, c.name, c.redirectURIs, c.createdAt); err != nil {
		return fmt.Errorf("mcpoauth: create client: %w", err)
	}
	return nil
}

func (s *store) client(ctx context.Context, id string) (*client, error) {
	c := client{id: id}
	err := s.pool.QueryRow(ctx, `SELECT name, redirect_uris, created_at FROM mcp_oauth_clients WHERE id = $1`, id).
		Scan(&c.name, &c.redirectURIs, &c.createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("mcpoauth: client: %w", err)
	}
	return &c, nil
}

// createRequest stores r and drops requests and codes nobody can use any more.
func (s *store) createRequest(ctx context.Context, r request, now time.Time) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM mcp_oauth_requests WHERE expires_at < $1`, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM mcp_oauth_codes WHERE expires_at < $1`, now.Add(-codeKeptFor)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO mcp_oauth_requests (id, client_id, redirect_uri, state, code_challenge, binding_hash, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, r.id, r.clientID, r.redirectURI, r.state, r.codeChallenge, r.bindingHash, r.expiresAt)
		return err
	})
	if err != nil {
		return fmt.Errorf("mcpoauth: create request: %w", err)
	}
	return nil
}

// querier is the pool or a transaction.
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// liveRequest is an unanswered, unexpired request, or nil.
func liveRequest(ctx context.Context, q querier, id uuid.UUID, now time.Time, lock string) (*request, error) {
	r := request{id: id}
	err := q.QueryRow(ctx, `SELECT r.client_id, c.name, r.user_id, r.redirect_uri, r.state, r.code_challenge, r.binding_hash, r.expires_at
		FROM mcp_oauth_requests r JOIN mcp_oauth_clients c ON c.id = r.client_id
		WHERE r.id = $1 AND r.consumed_at IS NULL AND r.expires_at > $2 `+lock, id, now).
		Scan(&r.clientID, &r.clientName, &r.userID, &r.redirectURI, &r.state, &r.codeChallenge, &r.bindingHash, &r.expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("mcpoauth: request: %w", err)
	}
	return &r, nil
}

// openRequest runs fn on the live request, locked, once check has accepted it.
func (s *store) openRequest(ctx context.Context, id uuid.UUID, now time.Time, check func(*request) error, fn func(pgx.Tx, *request) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		r, err := liveRequest(ctx, tx, id, now, `FOR UPDATE OF r`)
		if err != nil {
			return err
		}
		if err := check(r); err != nil {
			return err
		}
		return fn(tx, r)
	})
}

func stampUser(ctx context.Context, tx pgx.Tx, id, user uuid.UUID) error {
	_, err := tx.Exec(ctx, `UPDATE mcp_oauth_requests SET user_id = $2 WHERE id = $1`, id, user)
	return err
}

func consumeRequest(ctx context.Context, tx pgx.Tx, id, user uuid.UUID, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE mcp_oauth_requests SET user_id = $2, consumed_at = $3 WHERE id = $1`, id, user, now)
	return err
}

func createCode(ctx context.Context, tx pgx.Tx, hash []byte, c code, expiresAt time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO mcp_oauth_codes
		(code_hash, client_id, user_id, redirect_uri, code_challenge, name, access, allow_personal_data, connected_app_grants, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		hash, c.clientID, c.userID, c.redirectURI, c.codeChallenge, c.name, c.access, c.allowPersonalData, c.connectedApps, expiresAt)
	return err
}

// issued is a pair of new tokens, by hash.
type issued struct {
	accessHash       []byte
	accessExpiresAt  time.Time
	refreshHash      []byte
	refreshExpiresAt time.Time
}

// exchange spends the code and, when valid accepts it, writes the connection
// and its first tokens. Everything is one transaction, so a replay of the code
// always finds the connection to end. Nil means the code buys nothing; a code
// that valid refused is spent all the same.
func (s *store) exchange(ctx context.Context, codeHash []byte, now time.Time, valid func(code) bool, tokens issued) (*approval, error) {
	var granted *approval
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var c code
		var expiresAt time.Time
		var consumedAt *time.Time
		var connection *uuid.UUID
		err := tx.QueryRow(ctx, `SELECT o.client_id, c.name, o.user_id, o.redirect_uri, o.code_challenge, o.name, o.access,
			o.allow_personal_data, o.connected_app_grants, o.expires_at, o.consumed_at, o.connection_id
			FROM mcp_oauth_codes o JOIN mcp_oauth_clients c ON c.id = o.client_id WHERE o.code_hash = $1 FOR UPDATE OF o`, codeHash).
			Scan(&c.clientID, &c.clientName, &c.userID, &c.redirectURI, &c.codeChallenge, &c.name, &c.access,
				&c.allowPersonalData, &c.connectedApps, &expiresAt, &consumedAt, &connection)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if consumedAt != nil {
			// RFC 6749 §4.1.2: a code used twice was stolen, so what it
			// bought is revoked.
			if connection != nil {
				return s.conns.RevokeOAuth(ctx, tx, *connection)
			}
			return nil
		}
		if !expiresAt.After(now) {
			return nil
		}
		if !valid(c) {
			_, err := tx.Exec(ctx, `UPDATE mcp_oauth_codes SET consumed_at = $2 WHERE code_hash = $1`, codeHash, now)
			return err
		}
		id, err := s.conns.CreateOAuth(ctx, tx, mcp.OAuthGrant{
			User: c.userID, Name: c.name, ClientKind: kindForClientName(c.clientName), Access: c.access,
			AllowPersonalData: c.allowPersonalData, ConnectedAppGrants: c.connectedApps,
		})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO mcp_oauth_tokens (connection_id, client_id, access_hash, access_expires_at) VALUES ($1, $2, $3, $4)`,
			id, c.clientID, tokens.accessHash, tokens.accessExpiresAt); err != nil {
			return err
		}
		if err := createRefresh(ctx, tx, id, tokens); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE mcp_oauth_codes SET consumed_at = $2, connection_id = $3 WHERE code_hash = $1`, codeHash, now, id); err != nil {
			return err
		}
		granted = &c.approval
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("mcpoauth: exchange code: %w", err)
	}
	return granted, nil
}

func createRefresh(ctx context.Context, tx pgx.Tx, connection uuid.UUID, tokens issued) error {
	_, err := tx.Exec(ctx, `INSERT INTO mcp_oauth_refresh_tokens (token_hash, connection_id, expires_at) VALUES ($1, $2, $3)`,
		tokens.refreshHash, connection, tokens.refreshExpiresAt)
	return err
}

// rotate spends a refresh token and replaces both tokens of its connection.
// It returns the connection's current access, or "" when the token is not
// worth anything. A spent token that comes back ends the connection, unless it
// was spent within grace: that is a client refreshing twice at once, which is
// refused and changes nothing.
func (s *store) rotate(ctx context.Context, refreshHash []byte, clientID string, now time.Time, grace time.Duration, tokens issued) (string, error) {
	granted := ""
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var connection uuid.UUID
		var owner, access string
		var expiresAt time.Time
		var consumedAt, revokedAt *time.Time
		err := tx.QueryRow(ctx, `SELECT r.connection_id, t.client_id, r.expires_at, r.consumed_at, a.revoked_at, a.access
			FROM mcp_oauth_refresh_tokens r
			JOIN mcp_oauth_tokens t ON t.connection_id = r.connection_id
			JOIN agent_connections a ON a.id = r.connection_id
			WHERE r.token_hash = $1 FOR UPDATE OF r`, refreshHash).
			Scan(&connection, &owner, &expiresAt, &consumedAt, &revokedAt, &access)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if consumedAt != nil {
			inGrace := now.Sub(*consumedAt) <= grace
			s.log.WarnContext(ctx, "spent refresh token came back", "connection", connection, "revoked", !inGrace)
			if inGrace {
				return nil
			}
			return s.conns.RevokeOAuth(ctx, tx, connection)
		}
		if owner != clientID || !expiresAt.After(now) || revokedAt != nil {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE mcp_oauth_refresh_tokens SET consumed_at = $2 WHERE token_hash = $1`, refreshHash, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM mcp_oauth_refresh_tokens WHERE connection_id = $1 AND expires_at < $2`, connection, now); err != nil {
			return err
		}
		if err := createRefresh(ctx, tx, connection, tokens); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE mcp_oauth_tokens SET access_hash = $2, access_expires_at = $3 WHERE connection_id = $1`,
			connection, tokens.accessHash, tokens.accessExpiresAt); err != nil {
			return err
		}
		granted = access
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("mcpoauth: rotate refresh token: %w", err)
	}
	return granted, nil
}

// revoke ends the connection an access or refresh token belongs to. A token
// nobody knows, or another client's when clientID is given, is ignored.
func (s *store) revoke(ctx context.Context, hash []byte, clientID string) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var connection uuid.UUID
		err := tx.QueryRow(ctx, `SELECT connection_id FROM mcp_oauth_tokens
			WHERE (access_hash = $1 OR connection_id = (SELECT connection_id FROM mcp_oauth_refresh_tokens WHERE token_hash = $1))
			AND ($2 = '' OR client_id = $2) LIMIT 1`, hash, clientID).Scan(&connection)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return s.conns.RevokeOAuth(ctx, tx, connection)
	})
	if err != nil {
		return fmt.Errorf("mcpoauth: revoke: %w", err)
	}
	return nil
}
