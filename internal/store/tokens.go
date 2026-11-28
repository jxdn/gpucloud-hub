package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jxdn/gpucloud-api/api"
)

// APIToken is an API token row (doc 10 §7): the API view plus fields the API
// never returns. The embedded UserID is always set; handlers clear it for a
// user's own listing.
type APIToken struct {
	api.APIToken
	TokenHash string `json:"-"` // hex SHA-256 of the full "hub_pat_..." secret; never serialised
	Ephemeral bool   `json:"-"` // web-shell token (doc 10 §9.4): hidden from listings
}

// LogValue keeps the token hash out of logs (slog).
func (t APIToken) LogValue() slog.Value {
	return slog.GroupValue(slog.String("id", t.ID), slog.String("name", t.Name))
}

// NewAPIToken is the input to CreateAPIToken. The caller generates the ID
// (package ids) and the secret, and passes only the secret's prefix and hash.
type NewAPIToken struct {
	ID        string
	UserID    string
	Name      string
	Prefix    string
	TokenHash string
	Ephemeral bool
	TTL       time.Duration // lifetime from now; 0 = never expires
}

const tokenCols = `id, user_id, name, prefix, token_hash, ephemeral, expires_at, last_used_at, created_at`

// CreateAPIToken inserts a token. A duplicate name for the same user (or a
// duplicate hash) returns ErrConflict; an unknown user fails (foreign key).
func (o ops) CreateAPIToken(ctx context.Context, t NewAPIToken) (APIToken, error) {
	if t.TTL < 0 {
		return APIToken{}, fmt.Errorf("store: create token: negative TTL %s", t.TTL)
	}
	now := o.now()
	var expiresAt any
	if t.TTL > 0 {
		expiresAt = formatTime(now.Add(t.TTL))
	}
	_, err := o.db.ExecContext(ctx, `INSERT INTO api_tokens
		(id, user_id, name, prefix, token_hash, ephemeral, expires_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.UserID, t.Name, t.Prefix, t.TokenHash, t.Ephemeral, expiresAt, formatTime(now))
	if isUniqueViolation(err) {
		return APIToken{}, fmt.Errorf("store: token %q: %w", t.Name, ErrConflict)
	}
	if err != nil {
		return APIToken{}, fmt.Errorf("store: create token: %w", err)
	}
	return o.GetAPIToken(ctx, t.ID)
}

// GetAPIToken returns the token with this ID, expired or not, or ErrNotFound.
func (o ops) GetAPIToken(ctx context.Context, id string) (APIToken, error) {
	row := o.db.QueryRowContext(ctx, `SELECT `+tokenCols+` FROM api_tokens WHERE id = ?`, id)
	t, err := scanToken(row)
	if errors.Is(err, sql.ErrNoRows) {
		return APIToken{}, fmt.Errorf("store: token %s: %w", id, ErrNotFound)
	}
	return t, err
}

// GetAPITokenByHash returns the unexpired token with this hash. Missing and
// expired tokens both return ErrNotFound. Checking that the owner is enabled
// is the caller's job.
func (o ops) GetAPITokenByHash(ctx context.Context, tokenHash string) (APIToken, error) {
	row := o.db.QueryRowContext(ctx, `SELECT `+tokenCols+` FROM api_tokens
		WHERE token_hash = ? AND (expires_at IS NULL OR expires_at > ?)`, tokenHash, formatTime(o.now()))
	t, err := scanToken(row)
	if errors.Is(err, sql.ErrNoRows) {
		return APIToken{}, fmt.Errorf("store: token: %w", ErrNotFound)
	}
	return t, err
}

// ListAPITokens returns the non-ephemeral tokens of one user, or of every user
// when userID is empty (admin listing), expired ones included, newest first.
func (o ops) ListAPITokens(ctx context.Context, userID string) ([]APIToken, error) {
	q := `SELECT ` + tokenCols + ` FROM api_tokens WHERE ephemeral = 0`
	var args []any
	if userID != "" {
		q += ` AND user_id = ?`
		args = append(args, userID)
	}
	q += ` ORDER BY created_at DESC, id`
	rows, err := o.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list tokens: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []APIToken{}
	for rows.Next() {
		t, err := scanToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// CountActiveAPITokens returns how many non-ephemeral, unexpired tokens the
// user holds (the per-user cap, doc 10 §7).
func (o ops) CountActiveAPITokens(ctx context.Context, userID string) (int, error) {
	var n int
	err := o.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM api_tokens
		WHERE user_id = ? AND ephemeral = 0 AND (expires_at IS NULL OR expires_at > ?)`,
		userID, formatTime(o.now())).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count tokens of %s: %w", userID, err)
	}
	return n, nil
}

// TouchAPIToken sets last_used_at to now, but only if it is unset or at least
// TouchInterval old. It reports whether it wrote.
func (o ops) TouchAPIToken(ctx context.Context, id string) (bool, error) {
	now := o.now()
	res, err := o.db.ExecContext(ctx, `UPDATE api_tokens SET last_used_at = ?
		WHERE id = ? AND (last_used_at IS NULL OR last_used_at <= ?)`,
		formatTime(now), id, formatTime(now.Add(-TouchInterval)))
	if err != nil {
		return false, fmt.Errorf("store: touch token %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// DeleteAPIToken revokes a token. Returns ErrNotFound if there is no such token.
func (o ops) DeleteAPIToken(ctx context.Context, id string) error {
	res, err := o.db.ExecContext(ctx, `DELETE FROM api_tokens WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("store: delete token %s: %w", id, err)
	}
	return expectOne(res, "token", id)
}

func scanToken(r rowScanner) (APIToken, error) {
	var (
		t                   APIToken
		expiresAt, lastUsed sql.NullString
		createdAt           string
	)
	err := r.Scan(&t.ID, &t.UserID, &t.Name, &t.Prefix, &t.TokenHash, &t.Ephemeral, &expiresAt, &lastUsed, &createdAt)
	if err != nil {
		return APIToken{}, err
	}
	if t.CreatedAt, err = parseTime(createdAt); err != nil {
		return APIToken{}, err
	}
	if t.ExpiresAt, err = parseOptionalTime(expiresAt); err != nil {
		return APIToken{}, err
	}
	if t.LastUsedAt, err = parseOptionalTime(lastUsed); err != nil {
		return APIToken{}, err
	}
	return t, nil
}
