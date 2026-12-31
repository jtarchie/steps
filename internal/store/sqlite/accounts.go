package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/jtarchie/steps/internal/store"
)

// Accounts is the daemon-level handle on the people who sign in: sessions now, beside the pipelines rather than in one.
type Accounts struct {
	held     *pools
	path     string
	released atomic.Bool
}

var _ store.Accounts = (*Accounts)(nil)

// OpenAccounts opens the accounts handle on a state file, creating the file and its schema the way a first OpenStore would.
func OpenAccounts(path string) (*Accounts, error) {
	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		return nil, fmt.Errorf("could not create state directory for %q: %w", path, err)
	}

	err = createPrivate(path)
	if err != nil {
		return nil, err
	}

	ctx := context.Background()

	held, err := acquirePools(ctx, path)
	if err != nil {
		return nil, err
	}

	err = func() error {
		tx, err := held.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("could not open state db %q: %w", path, err)
		}

		defer func() { _ = tx.Rollback() }()

		err = initSchema(ctx, tx, path)
		if err != nil {
			return err
		}

		return tx.Commit()
	}()
	if err != nil {
		_ = held.drop()

		return nil, fmt.Errorf("could not open accounts in %q: %w", path, err)
	}

	return &Accounts{held: held, path: path}, nil
}

// Close lets go of the file's pools, closing them if nothing else holds them.
func (a *Accounts) Close() error {
	if a.released.Swap(true) {
		return nil
	}

	return a.held.drop()
}

// CreateSession records a signed-in browser by its token's digest, and sweeps sessions that ended, which is the table's only bound: what is left is one row per browser still signed in.
func (a *Accounts) CreateSession(ctx context.Context, session store.Session) error {
	now := nowNano()

	_, err := a.held.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ? OR revoked_at IS NOT NULL`, now)
	if err != nil {
		return fmt.Errorf("could not sweep ended sessions: %w", err)
	}

	_, err = a.held.db.ExecContext(ctx, `
		INSERT INTO sessions (token_hash, actor, created_at, expires_at) VALUES (?, ?, ?, ?)
	`, session.TokenHash, session.Actor, session.CreatedAt.UTC().Format(sortableNano), session.ExpiresAt.UTC().Format(sortableNano))
	if err != nil {
		return fmt.Errorf("could not record a session: %w", err)
	}

	return nil
}

// FindSession is the live session with this digest.
func (a *Accounts) FindSession(ctx context.Context, tokenHash string) (store.Session, bool, error) {
	var (
		session            store.Session
		created, expiresAt string
	)

	err := a.held.reads.QueryRowContext(ctx, `
		SELECT token_hash, actor, created_at, expires_at FROM sessions
		WHERE token_hash = ? AND revoked_at IS NULL AND expires_at > ?
	`, tokenHash, time.Now().UTC().Format(sortableNano)).Scan(&session.TokenHash, &session.Actor, &created, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return store.Session{}, false, nil
	}

	if err != nil {
		return store.Session{}, false, fmt.Errorf("could not read a session: %w", err)
	}

	session.CreatedAt, session.ExpiresAt = parseTimestamp(created), parseTimestamp(expiresAt)

	return session, true, nil
}

// RevokeSession ends a session; revoking one that is already gone is not an error, since signing out twice signs out once.
func (a *Accounts) RevokeSession(ctx context.Context, tokenHash string) error {
	_, err := a.held.db.ExecContext(ctx, `UPDATE sessions SET revoked_at = ? WHERE token_hash = ? AND revoked_at IS NULL`, nowNano(), tokenHash)
	if err != nil {
		return fmt.Errorf("could not revoke a session: %w", err)
	}

	return nil
}

// SaveUser replaces what was last recorded about a person.
func (a *Accounts) SaveUser(ctx context.Context, user store.User) error {
	orgs, groups := jsonList(user.Organizations), jsonList(user.Groups)

	_, err := a.held.db.ExecContext(ctx, `
		INSERT INTO users (actor, account_id, email, organizations, groups_json, refreshed_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (actor) DO UPDATE SET account_id = excluded.account_id, email = excluded.email, organizations = excluded.organizations,
			groups_json = excluded.groups_json, refreshed_at = excluded.refreshed_at
	`, user.Actor, user.AccountID, user.Email, orgs, groups, user.RefreshedAt.UTC().Format(sortableNano))
	if err != nil {
		return fmt.Errorf("could not record user %q: %w", user.Actor, err)
	}

	return nil
}

// FindUser is the person an actor names.
func (a *Accounts) FindUser(ctx context.Context, who string) (store.User, bool, error) {
	var (
		user                      store.User
		orgs, groups, refreshedAt string
	)

	err := a.held.reads.QueryRowContext(ctx, `
		SELECT actor, account_id, email, organizations, groups_json, refreshed_at FROM users WHERE actor = ?
	`, who).Scan(&user.Actor, &user.AccountID, &user.Email, &orgs, &groups, &refreshedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return store.User{}, false, nil
	}

	if err != nil {
		return store.User{}, false, fmt.Errorf("could not read user %q: %w", who, err)
	}

	// A corrupt column must not read as "no groups": a rule written as an exclusion would then match.
	err = errors.Join(json.Unmarshal([]byte(orgs), &user.Organizations), json.Unmarshal([]byte(groups), &user.Groups))
	if err != nil {
		return store.User{}, false, fmt.Errorf("could not decode user %q: %w", who, err)
	}

	user.RefreshedAt = parseTimestamp(refreshedAt)

	return user, true, nil
}

// RegisterClient records a self-registered agent. At limit the oldest client holding no token makes room, and only a table of clients in use refuses. The count and the insert share a transaction, so two registrations racing for the last place cannot both have it.
func (a *Accounts) RegisterClient(ctx context.Context, client store.OAuthClient, limit int) error {
	tx, err := a.held.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("could not register a client: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `DELETE FROM oauth_clients WHERE created_at < ? AND id NOT IN (SELECT client_id FROM oauth_tokens)`,
		client.CreatedAt.Add(-store.UnusedClientTTL).UTC().Format(sortableNano))
	if err != nil {
		return fmt.Errorf("could not register a client: %w", err)
	}

	var count int

	err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM oauth_clients`).Scan(&count)
	if err != nil {
		return fmt.Errorf("could not register a client: %w", err)
	}

	if limit > 0 && count >= limit {
		evicted, err := tx.ExecContext(ctx, `
			DELETE FROM oauth_clients WHERE id IN (
				SELECT id FROM oauth_clients WHERE id NOT IN (SELECT client_id FROM oauth_tokens) ORDER BY created_at, rowid LIMIT ?
			)
		`, count-limit+1)
		if err != nil {
			return fmt.Errorf("could not register a client: %w", err)
		}

		gone, err := evicted.RowsAffected()
		if err != nil {
			return fmt.Errorf("could not register a client: %w", err)
		}

		if gone < int64(count-limit+1) {
			return store.ErrTooManyClients
		}
	}

	_, err = tx.ExecContext(ctx, `INSERT INTO oauth_clients (id, name, redirect_uris, created_at) VALUES (?, ?, ?, ?)`,
		client.ID, client.Name, jsonList(client.RedirectURIs), client.CreatedAt.UTC().Format(sortableNano))
	if err != nil {
		return fmt.Errorf("could not register a client: %w", err)
	}

	return tx.Commit() //nolint:wrapcheck // a commit failure says nothing more with a prefix
}

// FindClient is a registered agent by its id.
func (a *Accounts) FindClient(ctx context.Context, id string) (store.OAuthClient, bool, error) {
	var (
		client             store.OAuthClient
		redirects, created string
	)

	err := a.held.reads.QueryRowContext(ctx, `SELECT id, name, redirect_uris, created_at FROM oauth_clients WHERE id = ?`, id).
		Scan(&client.ID, &client.Name, &redirects, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return store.OAuthClient{}, false, nil
	}

	if err != nil {
		return store.OAuthClient{}, false, fmt.Errorf("could not read a client: %w", err)
	}

	err = json.Unmarshal([]byte(redirects), &client.RedirectURIs)
	if err != nil {
		return store.OAuthClient{}, false, fmt.Errorf("could not decode the redirect uris of client %q: %w", id, err)
	}

	client.CreatedAt = parseTimestamp(created)

	return client, true, nil
}

// IssueToken records a token by its digest, sweeping ones that ended.
func (a *Accounts) IssueToken(ctx context.Context, token store.OAuthToken) error {
	if !token.Grant.Kind.Valid() {
		return fmt.Errorf("could not issue a token: %w", store.ErrUnknownGrantKind)
	}

	_, err := a.held.db.ExecContext(ctx, `DELETE FROM oauth_tokens WHERE expires_at <= ? OR revoked_at IS NOT NULL`, nowNano())
	if err != nil {
		return fmt.Errorf("could not sweep ended tokens: %w", err)
	}

	result, err := a.held.db.ExecContext(ctx, `
		INSERT INTO oauth_tokens (token_hash, kind, grant_kind, client_id, actor, pipeline_id, export, created_at, expires_at)
		SELECT ?, ?, ?, ?, ?, p.id, ?, ?, ?
		FROM (SELECT 1) LEFT JOIN pipelines p ON p.name = ? AND ? = 'export'
		WHERE ? = 'read' OR p.id IS NOT NULL
	`, token.TokenHash, token.Kind, token.Grant.Kind, token.Grant.ClientID, token.Grant.Actor, token.Grant.Export,
		token.CreatedAt.UTC().Format(sortableNano), token.ExpiresAt.UTC().Format(sortableNano),
		token.Grant.Pipeline, token.Grant.Kind, token.Grant.Kind)
	if err != nil {
		return fmt.Errorf("could not issue a token: %w", err)
	}

	inserted, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("could not issue a token: %w", err)
	}

	if inserted == 0 {
		return fmt.Errorf("could not issue a token for pipeline %q: %w", token.Grant.Pipeline, store.ErrNoSuchPipeline)
	}

	return nil
}

// FindToken is the live token with this digest.
func (a *Accounts) FindToken(ctx context.Context, tokenHash string) (store.OAuthToken, bool, error) {
	var (
		token              store.OAuthToken
		created, expiresAt string
	)

	err := a.held.reads.QueryRowContext(ctx, `
		SELECT t.token_hash, t.kind, t.grant_kind, t.client_id, t.actor, COALESCE(p.name, ''), t.export, t.created_at, t.expires_at
		FROM oauth_tokens t LEFT JOIN pipelines p ON p.id = t.pipeline_id
		WHERE t.token_hash = ? AND t.revoked_at IS NULL AND t.expires_at > ?
	`, tokenHash, nowNano()).Scan(&token.TokenHash, &token.Kind, &token.Grant.Kind, &token.Grant.ClientID, &token.Grant.Actor,
		&token.Grant.Pipeline, &token.Grant.Export, &created, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return store.OAuthToken{}, false, nil
	}

	if err != nil {
		return store.OAuthToken{}, false, fmt.Errorf("could not read a token: %w", err)
	}

	token.CreatedAt, token.ExpiresAt = parseTimestamp(created), parseTimestamp(expiresAt)

	return token, true, nil
}

// RevokeToken ends one token.
func (a *Accounts) RevokeToken(ctx context.Context, tokenHash string) (bool, error) {
	result, err := a.held.db.ExecContext(ctx, `UPDATE oauth_tokens SET revoked_at = ? WHERE token_hash = ? AND revoked_at IS NULL`, nowNano(), tokenHash)
	if err != nil {
		return false, fmt.Errorf("could not revoke a token: %w", err)
	}

	changed, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("could not revoke a token: %w", err)
	}

	return changed > 0, nil
}

// RevokeGrant ends every token under one grant.
func (a *Accounts) RevokeGrant(ctx context.Context, grant store.Grant) error {
	_, err := a.held.db.ExecContext(ctx, `
		UPDATE oauth_tokens SET revoked_at = ?
		WHERE grant_kind = ? AND client_id = ? AND actor = ? AND export = ? AND revoked_at IS NULL
		  AND pipeline_id IS (SELECT id FROM pipelines WHERE name = ?)
	`, nowNano(), grant.Kind, grant.ClientID, grant.Actor, grant.Export, grant.Pipeline)
	if err != nil {
		return fmt.Errorf("could not revoke a grant: %w", err)
	}

	return nil
}

// Grants are the live connections, newest first.
func (a *Accounts) Grants(ctx context.Context, filter store.Grant) ([]store.Connection, error) {
	return collect(ctx, a.held.reads, "connections", `
		SELECT t.grant_kind, t.client_id, c.name, c.redirect_uris, t.actor, COALESCE(p.name, ''), t.export, MIN(t.created_at)
		FROM oauth_tokens t JOIN oauth_clients c ON c.id = t.client_id LEFT JOIN pipelines p ON p.id = t.pipeline_id
		WHERE t.revoked_at IS NULL AND t.expires_at > ?
		  AND (? = '' OR t.grant_kind = ?)
		  AND (? = '' OR t.client_id = ?) AND (? = '' OR t.actor = ?)
		  AND (? = '' OR p.name = ?) AND (? = '' OR t.export = ?)
		GROUP BY t.grant_kind, t.client_id, c.name, c.redirect_uris, t.actor, t.pipeline_id, p.name, t.export
		ORDER BY MIN(t.created_at) DESC
	`, []any{nowNano(), filter.Kind, filter.Kind, filter.ClientID, filter.ClientID, filter.Actor, filter.Actor, filter.Pipeline, filter.Pipeline, filter.Export, filter.Export},
		func(rows *sql.Rows) (store.Connection, error) {
			var (
				conn               store.Connection
				redirects, created string
			)

			err := rows.Scan(&conn.Kind, &conn.ClientID, &conn.Client, &redirects, &conn.Actor, &conn.Pipeline, &conn.Export, &created)
			if err != nil {
				return store.Connection{}, fmt.Errorf("scan: %w", err)
			}

			err = json.Unmarshal([]byte(redirects), &conn.RedirectURIs)
			if err != nil {
				return store.Connection{}, fmt.Errorf("could not decode the redirect uris of client %q: %w", conn.ClientID, err)
			}

			conn.AuthorizedAt = parseTimestamp(created)

			return conn, nil
		})
}
