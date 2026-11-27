package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// TouchInterval is how often a session's last_seen_at or a token's last_used_at
// is written at most (doc 10 §6, §7).
const TouchInterval = time.Minute

// Session is a browser login (doc 10 §6). Only the SHA-256 of the session ID is stored.
type Session struct {
	IDHash     string
	UserID     string
	CreatedAt  time.Time
	LastSeenAt time.Time
	ExpiresAt  time.Time // absolute expiry
	IP         string
	UserAgent  string
}

// NewSession is the input to CreateSession.
type NewSession struct {
	IDHash    string // hex SHA-256 of the session ID; never the ID itself
	UserID    string
	IP        string
	UserAgent string
	MaxAge    time.Duration // absolute lifetime (HUB_SESSION_MAX_AGE); must be positive
}

const sessionCols = `id_hash, user_id, created_at, last_seen_at, expires_at, ip, user_agent`

// CreateSession inserts a session that expires MaxAge from now. An unknown
// user fails (foreign key); a duplicate hash returns ErrConflict.
func (o ops) CreateSession(ctx context.Context, s NewSession) (Session, error) {
	if s.MaxAge <= 0 {
		return Session{}, fmt.Errorf("store: create session: max age must be positive, got %s", s.MaxAge)
	}
	now := o.now()
	_, err := o.db.ExecContext(ctx, `INSERT INTO sessions (`+sessionCols+`) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		s.IDHash, s.UserID, formatTime(now), formatTime(now), formatTime(now.Add(s.MaxAge)), s.IP, s.UserAgent)
	if isUniqueViolation(err) {
		return Session{}, fmt.Errorf("store: session: %w", ErrConflict)
	}
	if err != nil {
		return Session{}, fmt.Errorf("store: create session: %w", err)
	}
	row := o.db.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM sessions WHERE id_hash = ?`, s.IDHash)
	return scanSession(row)
}

// GetSession returns the session with this ID hash if it is still valid: now is
// before its absolute expiry and less than idleTimeout after its last_seen_at.
// Missing and expired sessions both return ErrNotFound.
func (o ops) GetSession(ctx context.Context, idHash string, idleTimeout time.Duration) (Session, error) {
	if idleTimeout <= 0 {
		return Session{}, fmt.Errorf("store: get session: idle timeout must be positive, got %s", idleTimeout)
	}
	now := o.now()
	row := o.db.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM sessions
		WHERE id_hash = ? AND expires_at > ? AND last_seen_at > ?`,
		idHash, formatTime(now), formatTime(now.Add(-idleTimeout)))
	s, err := scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, fmt.Errorf("store: session: %w", ErrNotFound)
	}
	return s, err
}

// TouchSession slides the idle timeout: it sets last_seen_at to now, but only
// if the last write is at least TouchInterval old. It reports whether it wrote.
func (o ops) TouchSession(ctx context.Context, idHash string) (bool, error) {
	now := o.now()
	res, err := o.db.ExecContext(ctx, `UPDATE sessions SET last_seen_at = ? WHERE id_hash = ? AND last_seen_at <= ?`,
		formatTime(now), idHash, formatTime(now.Add(-TouchInterval)))
	if err != nil {
		return false, fmt.Errorf("store: touch session: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// DeleteSession deletes one session (logout). Returns ErrNotFound if there is none.
func (o ops) DeleteSession(ctx context.Context, idHash string) error {
	res, err := o.db.ExecContext(ctx, `DELETE FROM sessions WHERE id_hash = ?`, idHash)
	if err != nil {
		return fmt.Errorf("store: delete session: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("store: session: %w", ErrNotFound)
	}
	return nil
}

// DeleteUserSessions deletes every session of a user except keepIDHash (the
// current session on password change; empty to delete all, e.g. on disable).
// It returns how many it deleted.
func (o ops) DeleteUserSessions(ctx context.Context, userID, keepIDHash string) (int64, error) {
	res, err := o.db.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ? AND id_hash <> ?`, userID, keepIDHash)
	if err != nil {
		return 0, fmt.Errorf("store: delete sessions of user %s: %w", userID, err)
	}
	return res.RowsAffected()
}

// DeleteExpiredSessions deletes every session past its absolute expiry or idle
// for idleTimeout or longer (the 10-minute cleanup job, doc 10 §6). It returns
// how many it deleted.
func (o ops) DeleteExpiredSessions(ctx context.Context, idleTimeout time.Duration) (int64, error) {
	if idleTimeout <= 0 {
		return 0, fmt.Errorf("store: delete expired sessions: idle timeout must be positive, got %s", idleTimeout)
	}
	now := o.now()
	res, err := o.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ? OR last_seen_at <= ?`,
		formatTime(now), formatTime(now.Add(-idleTimeout)))
	if err != nil {
		return 0, fmt.Errorf("store: delete expired sessions: %w", err)
	}
	return res.RowsAffected()
}

func scanSession(r rowScanner) (Session, error) {
	var (
		s                              Session
		createdAt, lastSeen, expiresAt string
	)
	if err := r.Scan(&s.IDHash, &s.UserID, &createdAt, &lastSeen, &expiresAt, &s.IP, &s.UserAgent); err != nil {
		return Session{}, err
	}
	var err error
	if s.CreatedAt, err = parseTime(createdAt); err != nil {
		return Session{}, err
	}
	if s.LastSeenAt, err = parseTime(lastSeen); err != nil {
		return Session{}, err
	}
	if s.ExpiresAt, err = parseTime(expiresAt); err != nil {
		return Session{}, err
	}
	return s, nil
}
