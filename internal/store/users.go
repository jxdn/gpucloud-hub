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

// User is a user row: the API view plus fields the API never returns.
type User struct {
	api.User
	// The fields below are hub-internal: never serialised, so writing or
	// logging a store.User by mistake can't leak the password hash.
	ExternalID   string     `json:"-"` // local: same as ID; ldap: objectGUID / entryUUID
	PasswordHash string     `json:"-"` // argon2id PHC string; empty for directory users
	LastSyncedAt *time.Time `json:"-"` // last background sync (ldap)
	UpdatedAt    time.Time  `json:"-"`
}

// LogValue keeps the password hash out of logs (slog).
func (u User) LogValue() slog.Value {
	return slog.GroupValue(slog.String("id", u.ID), slog.String("username", u.Username))
}

// NewUser is the input to CreateUser. The caller generates the ID (package ids),
// normalises the username (api.NormalizeUsername) and hashes the password.
type NewUser struct {
	ID                 string
	ProviderID         string
	ExternalID         string // empty = same as ID (local users)
	Username           string
	Email              string
	DisplayName        string
	Role               api.Role
	PasswordHash       string // empty = no password (directory users)
	MustChangePassword bool
}

const userCols = `id, provider_id, external_id, username, email, display_name, role, password_hash,
	must_change_password, disabled, last_login_at, last_synced_at, created_at, updated_at, billing_code`

// CreateUser inserts a user. A duplicate (provider, username) or
// (provider, external ID) returns ErrConflict.
func (o ops) CreateUser(ctx context.Context, u NewUser) (User, error) {
	if u.ExternalID == "" {
		u.ExternalID = u.ID
	}
	now := formatTime(o.now())
	_, err := o.db.ExecContext(ctx, `INSERT INTO users (id, provider_id, external_id, username, email,
		display_name, role, password_hash, must_change_password, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		u.ID, u.ProviderID, u.ExternalID, u.Username, u.Email, u.DisplayName, u.Role,
		nullable(u.PasswordHash), u.MustChangePassword, now, now)
	if isUniqueViolation(err) {
		return User{}, fmt.Errorf("store: user %s:%s: %w", u.ProviderID, u.Username, ErrConflict)
	}
	if err != nil {
		return User{}, fmt.Errorf("store: create user: %w", err)
	}
	return o.GetUser(ctx, u.ID)
}

// GetUser returns the user with this ID, or ErrNotFound.
func (o ops) GetUser(ctx context.Context, id string) (User, error) {
	row := o.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE id = ?`, id)
	return scanUserRow(row, id)
}

// GetUserByUsername returns the user with this provider and (normalised)
// username, or ErrNotFound.
func (o ops) GetUserByUsername(ctx context.Context, providerID, username string) (User, error) {
	row := o.db.QueryRowContext(ctx,
		`SELECT `+userCols+` FROM users WHERE provider_id = ? AND username = ?`, providerID, username)
	return scanUserRow(row, providerID+":"+username)
}

// GetUserByExternalID returns the user with this provider and external ID, or ErrNotFound.
func (o ops) GetUserByExternalID(ctx context.Context, providerID, externalID string) (User, error) {
	row := o.db.QueryRowContext(ctx,
		`SELECT `+userCols+` FROM users WHERE provider_id = ? AND external_id = ?`, providerID, externalID)
	return scanUserRow(row, providerID+":"+externalID)
}

// ListUsers returns every user, sorted by provider and username.
func (o ops) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := o.db.QueryContext(ctx, `SELECT `+userCols+` FROM users ORDER BY provider_id, username`)
	if err != nil {
		return nil, fmt.Errorf("store: list users: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []User{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// CountEnabledLocalAdmins counts enabled admins of the local provider, for the
// bootstrap admin (doc 10 §4.2) and the last-admin guard (§4.4). Run it in the
// same transaction as the change it guards.
func (o ops) CountEnabledLocalAdmins(ctx context.Context) (int, error) {
	var n int
	err := o.db.QueryRowContext(ctx,
		`SELECT count(*) FROM users WHERE provider_id = ? AND role = ? AND disabled = 0`,
		api.ProviderLocal, api.RoleAdmin).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count local admins: %w", err)
	}
	return n, nil
}

// SetUserBillingCode sets a user's billing code ("" clears it; spec 13 §10.1).
func (o ops) SetUserBillingCode(ctx context.Context, id, code string) error {
	return o.updateUser(ctx, id, `billing_code = ?`, code)
}

// SetUserRole changes a user's role. In the same transaction, a role that
// can't own GPU pods (OrphansPods) stops and orphans the user's pods, and a
// role that can un-orphans them unless the user is disabled (spec 13 D8).
func (o ops) SetUserRole(ctx context.Context, id string, role api.Role) error {
	return o.atomic(ctx, func(tx *Tx) error {
		u, err := tx.GetUser(ctx, id)
		if err != nil {
			return err
		}
		if err := tx.updateUser(ctx, id, `role = ?`, role); err != nil {
			return err
		}
		switch {
		case OrphansPods(role):
			return tx.orphanUserPods(ctx, id, "its owner's role changed to "+string(role))
		case !u.Disabled:
			return tx.unorphanUserPods(ctx, id)
		}
		return nil
	})
}

// SetUserDisabled disables or enables a user. Deleting their sessions is the
// caller's job (DeleteUserSessions), in the same transaction. Disabling
// stops and orphans the user's GPU pods; enabling un-orphans them (they
// stay stopped) unless the role can't own pods (spec 13 D8).
func (o ops) SetUserDisabled(ctx context.Context, id string, disabled bool) error {
	return o.atomic(ctx, func(tx *Tx) error {
		u, err := tx.GetUser(ctx, id)
		if err != nil {
			return err
		}
		if err := tx.updateUser(ctx, id, `disabled = ?`, disabled); err != nil {
			return err
		}
		switch {
		case disabled:
			return tx.orphanUserPods(ctx, id, "its owner was disabled")
		case !OrphansPods(u.Role):
			return tx.unorphanUserPods(ctx, id)
		}
		return nil
	})
}

// DisableUser disables a user and deletes all their sessions in one
// transaction (doc 10 §6), returning how many sessions it deleted. Their
// tokens stay but stop working while the user is disabled (doc 10 §7).
func (o ops) DisableUser(ctx context.Context, id string) (int64, error) {
	var n int64
	err := o.atomic(ctx, func(tx *Tx) error {
		if err := tx.SetUserDisabled(ctx, id, true); err != nil {
			return err
		}
		var err error
		n, err = tx.DeleteUserSessions(ctx, id, "")
		return err
	})
	return n, err
}

// SetUserPassword stores a new password hash and the must-change flag
// (true after an admin reset, false after the user changed it).
func (o ops) SetUserPassword(ctx context.Context, id, passwordHash string, mustChange bool) error {
	return o.updateUser(ctx, id, `password_hash = ?, must_change_password = ?`, passwordHash, mustChange)
}

// RecordUserLogin sets last_login_at to now.
func (o ops) RecordUserLogin(ctx context.Context, id string) error {
	return o.updateUser(ctx, id, `last_login_at = ?`, formatTime(o.now()))
}

// DeleteUser deletes the user; their sessions and API tokens go with it
// (ON DELETE CASCADE). Events are kept, and so are their GPU pods, stopped
// and orphaned in the same transaction for admins to destroy (spec 13 D8).
// Returns ErrNotFound if there is no such user.
func (o ops) DeleteUser(ctx context.Context, id string) error {
	return o.atomic(ctx, func(tx *Tx) error {
		res, err := tx.db.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, id)
		if err != nil {
			return fmt.Errorf("store: delete user %s: %w", id, err)
		}
		if err := expectOne(res, "user", id); err != nil {
			return err
		}
		return tx.orphanUserPods(ctx, id, "its owner was deleted")
	})
}

// updateUser sets the given columns and updated_at on one user.
func (o ops) updateUser(ctx context.Context, id, set string, args ...any) error {
	args = append(args, formatTime(o.now()), id)
	res, err := o.db.ExecContext(ctx, `UPDATE users SET `+set+`, updated_at = ? WHERE id = ?`, args...)
	if err != nil {
		return fmt.Errorf("store: update user %s: %w", id, err)
	}
	return expectOne(res, "user", id)
}

func scanUserRow(row *sql.Row, key string) (User, error) {
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, fmt.Errorf("store: user %s: %w", key, ErrNotFound)
	}
	return u, err
}

func scanUser(r rowScanner) (User, error) {
	var (
		u                     User
		role                  string
		passwordHash          sql.NullString
		lastLogin, lastSynced sql.NullString
		createdAt, updatedAt  string
		mustChange, disabled  bool
	)
	err := r.Scan(&u.ID, &u.ProviderID, &u.ExternalID, &u.Username, &u.Email, &u.DisplayName, &role,
		&passwordHash, &mustChange, &disabled, &lastLogin, &lastSynced, &createdAt, &updatedAt, &u.BillingCode)
	if err != nil {
		return User{}, err
	}
	u.Role = api.Role(role)
	u.PasswordHash = passwordHash.String
	u.MustChangePassword, u.Disabled = mustChange, disabled
	if u.CreatedAt, err = parseTime(createdAt); err != nil {
		return User{}, err
	}
	if u.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return User{}, err
	}
	if u.LastLoginAt, err = parseOptionalTime(lastLogin); err != nil {
		return User{}, err
	}
	if u.LastSyncedAt, err = parseOptionalTime(lastSynced); err != nil {
		return User{}, err
	}
	return u, nil
}
