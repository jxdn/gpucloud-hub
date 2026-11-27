package store

import (
	"context"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
	"github.com/stretchr/testify/require"
)

func TestCreateAndGetUser(t *testing.T) {
	s, _ := openManual(t)
	ctx := context.Background()

	id := ids.NewUserID()
	u, err := s.CreateUser(ctx, NewUser{
		ID: id, ProviderID: api.ProviderLocal, Username: "admin", Email: "admin@example.com",
		DisplayName: "Admin", Role: api.RoleAdmin, PasswordHash: "$argon2id$fake", MustChangePassword: true,
	})
	require.NoError(t, err)
	require.Equal(t, id, u.ID)
	require.Equal(t, id, u.ExternalID, "local users: external_id defaults to the ID")
	require.Equal(t, api.ProviderLocal, u.ProviderID)
	require.Equal(t, "admin", u.Username)
	require.Equal(t, "admin@example.com", u.Email)
	require.Equal(t, "Admin", u.DisplayName)
	require.Equal(t, api.RoleAdmin, u.Role)
	require.Equal(t, "$argon2id$fake", u.PasswordHash)
	require.True(t, u.MustChangePassword)
	require.False(t, u.Disabled)
	require.Nil(t, u.LastLoginAt)
	require.Nil(t, u.LastSyncedAt)
	require.Equal(t, authStart, u.CreatedAt)
	require.Equal(t, authStart, u.UpdatedAt)

	byName, err := s.GetUserByUsername(ctx, api.ProviderLocal, "admin")
	require.NoError(t, err)
	require.Equal(t, u, byName)
	byExt, err := s.GetUserByExternalID(ctx, api.ProviderLocal, id)
	require.NoError(t, err)
	require.Equal(t, u, byExt)

	// Directory user: explicit external ID, no password (NULL reads back empty).
	d, err := s.CreateUser(ctx, NewUser{
		ID: ids.NewUserID(), ProviderID: "corp-ad", ExternalID: "guid-1", Username: "alice", Role: api.RoleViewer,
	})
	require.NoError(t, err)
	require.Equal(t, "guid-1", d.ExternalID)
	require.Empty(t, d.PasswordHash)
	var isNull bool
	require.NoError(t, s.sqlDB.QueryRowContext(ctx, `SELECT password_hash IS NULL FROM users WHERE id = ?`, d.ID).Scan(&isNull))
	require.True(t, isNull)

	for _, get := range []func() (User, error){
		func() (User, error) { return s.GetUser(ctx, "u-zzzzzzzzzz") },
		func() (User, error) { return s.GetUserByUsername(ctx, api.ProviderLocal, "nobody") },
		func() (User, error) { return s.GetUserByUsername(ctx, "corp-ad", "admin") },
		func() (User, error) { return s.GetUserByExternalID(ctx, "corp-ad", "guid-2") },
	} {
		_, err := get()
		require.ErrorIs(t, err, ErrNotFound)
	}
}

func TestUserUniqueConstraints(t *testing.T) {
	s, _ := openManual(t)
	ctx := context.Background()
	mustUser(t, s, api.ProviderLocal, "alice", api.RoleViewer)
	_, err := s.CreateUser(ctx, NewUser{ID: ids.NewUserID(), ProviderID: "corp-ad", ExternalID: "guid-1", Username: "bob", Role: api.RoleViewer})
	require.NoError(t, err)

	tests := []struct {
		name    string
		u       NewUser
		wantErr error
	}{
		{"same provider and username", NewUser{ProviderID: api.ProviderLocal, Username: "alice"}, ErrConflict},
		{"same provider and external id", NewUser{ProviderID: "corp-ad", ExternalID: "guid-1", Username: "bob2"}, ErrConflict},
		{"same username, other provider", NewUser{ProviderID: "corp-ad", ExternalID: "guid-2", Username: "alice"}, nil},
		{"same external id, other provider", NewUser{ProviderID: "other-ldap", ExternalID: "guid-1", Username: "bob"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.u.ID, tt.u.Role = ids.NewUserID(), api.RoleViewer
			_, err := s.CreateUser(ctx, tt.u)
			if tt.wantErr == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tt.wantErr)
		})
	}

	// Duplicate primary key is a conflict too.
	a, err := s.GetUserByUsername(ctx, api.ProviderLocal, "alice")
	require.NoError(t, err)
	_, err = s.CreateUser(ctx, NewUser{ID: a.ID, ProviderID: api.ProviderLocal, ExternalID: "ext-carol", Username: "carol", Role: api.RoleViewer})
	require.ErrorIs(t, err, ErrConflict)
}

func TestListUsers(t *testing.T) {
	s, _ := openManual(t)
	ctx := context.Background()
	empty, err := s.ListUsers(ctx)
	require.NoError(t, err)
	require.NotNil(t, empty)
	require.Empty(t, empty)

	mustUser(t, s, api.ProviderLocal, "zed", api.RoleViewer)
	mustUser(t, s, "corp-ad", "alice", api.RoleViewer)
	mustUser(t, s, api.ProviderLocal, "admin", api.RoleAdmin)

	us, err := s.ListUsers(ctx)
	require.NoError(t, err)
	got := make([]string, len(us))
	for i, u := range us {
		got[i] = UserActor(u.ProviderID, u.Username)
	}
	require.Equal(t, []string{"corp-ad:alice", "local:admin", "local:zed"}, got)
}

func TestUserUpdates(t *testing.T) {
	s, clock := openManual(t)
	ctx := context.Background()
	u := mustUser(t, s, api.ProviderLocal, "op", api.RoleOperator)

	clock.Advance(time.Minute)
	require.NoError(t, s.SetUserRole(ctx, u.ID, api.RoleViewer))
	clock.Advance(time.Minute)
	require.NoError(t, s.SetUserDisabled(ctx, u.ID, true))
	clock.Advance(time.Minute)
	require.NoError(t, s.SetUserPassword(ctx, u.ID, "$argon2id$new", true))
	clock.Advance(time.Minute)
	require.NoError(t, s.RecordUserLogin(ctx, u.ID))

	got, err := s.GetUser(ctx, u.ID)
	require.NoError(t, err)
	require.Equal(t, api.RoleViewer, got.Role)
	require.True(t, got.Disabled)
	require.Equal(t, "$argon2id$new", got.PasswordHash)
	require.True(t, got.MustChangePassword)
	require.NotNil(t, got.LastLoginAt)
	require.Equal(t, authStart.Add(4*time.Minute), *got.LastLoginAt)
	require.Equal(t, authStart.Add(4*time.Minute), got.UpdatedAt)
	require.Equal(t, authStart, got.CreatedAt)

	require.NoError(t, s.SetUserDisabled(ctx, u.ID, false))
	require.NoError(t, s.SetUserPassword(ctx, u.ID, "$argon2id$chosen", false))
	got, err = s.GetUser(ctx, u.ID)
	require.NoError(t, err)
	require.False(t, got.Disabled)
	require.False(t, got.MustChangePassword)

	missing := "u-zzzzzzzzzz"
	require.ErrorIs(t, s.SetUserRole(ctx, missing, api.RoleAdmin), ErrNotFound)
	require.ErrorIs(t, s.SetUserDisabled(ctx, missing, true), ErrNotFound)
	require.ErrorIs(t, s.SetUserPassword(ctx, missing, "h", false), ErrNotFound)
	require.ErrorIs(t, s.RecordUserLogin(ctx, missing), ErrNotFound)
	require.ErrorIs(t, s.DeleteUser(ctx, missing), ErrNotFound)
}

func TestCountEnabledLocalAdmins(t *testing.T) {
	s, _ := openManual(t)
	ctx := context.Background()
	count := func() int {
		n, err := s.CountEnabledLocalAdmins(ctx)
		require.NoError(t, err)
		return n
	}
	require.Equal(t, 0, count())

	admin := mustUser(t, s, api.ProviderLocal, "admin", api.RoleAdmin)
	mustUser(t, s, api.ProviderLocal, "op", api.RoleOperator)
	mustUser(t, s, "corp-ad", "alice", api.RoleAdmin) // directory admins don't count (doc 10 §4.4)
	require.Equal(t, 1, count())

	second := mustUser(t, s, api.ProviderLocal, "admin2", api.RoleAdmin)
	require.Equal(t, 2, count())
	require.NoError(t, s.SetUserDisabled(ctx, second.ID, true))
	require.Equal(t, 1, count())

	// The last-admin guard pattern: count and change in one transaction.
	err := s.InTx(ctx, func(tx *Tx) error {
		if err := tx.SetUserRole(ctx, admin.ID, api.RoleViewer); err != nil {
			return err
		}
		n, err := tx.CountEnabledLocalAdmins(ctx)
		require.NoError(t, err)
		require.Equal(t, 0, n)
		return ErrConflict // refuse: roll back
	})
	require.ErrorIs(t, err, ErrConflict)
	require.Equal(t, 1, count(), "rolled back")
}

// Deleting a user removes their sessions and tokens (ON DELETE CASCADE), not other users' data or events.
func TestDeleteUserCascades(t *testing.T) {
	s, _ := openManual(t)
	ctx := context.Background()
	gone := mustUser(t, s, api.ProviderLocal, "gone", api.RoleViewer)
	kept := mustUser(t, s, api.ProviderLocal, "kept", api.RoleViewer)

	for _, u := range []User{gone, kept} {
		_, err := s.CreateSession(ctx, NewSession{IDHash: ids.HashToken("s-" + u.ID), UserID: u.ID, MaxAge: time.Hour})
		require.NoError(t, err)
		_, err = s.CreateAPIToken(ctx, NewAPIToken{
			ID: ids.NewAPITokenID(), UserID: u.ID, Name: "cli", Prefix: "p", TokenHash: ids.HashToken("t-" + u.ID),
		})
		require.NoError(t, err)
		_, err = s.CreateAPIToken(ctx, NewAPIToken{
			ID: ids.NewAPITokenID(), UserID: u.ID, Name: "web-shell-x", Prefix: "p", TokenHash: ids.HashToken("e-" + u.ID), Ephemeral: true,
		})
		require.NoError(t, err)
	}
	_, err := s.AddEvent(ctx, api.Event{Type: EventAuthLoginSucceeded, Message: "x", Actor: UserActor(gone.ProviderID, gone.Username)})
	require.NoError(t, err)

	require.NoError(t, s.DeleteUser(ctx, gone.ID))

	countRows := func(table, userID string) int {
		var n int
		require.NoError(t, s.sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE user_id = ?`, userID).Scan(&n))
		return n
	}
	require.Equal(t, 0, countRows("sessions", gone.ID))
	require.Equal(t, 0, countRows("api_tokens", gone.ID))
	require.Equal(t, 1, countRows("sessions", kept.ID))
	require.Equal(t, 2, countRows("api_tokens", kept.ID))
	_, err = s.GetAPITokenByHash(ctx, ids.HashToken("t-"+gone.ID))
	require.ErrorIs(t, err, ErrNotFound)

	evs, err := s.ListEvents(ctx, EventFilter{Actor: "local:gone"})
	require.NoError(t, err)
	require.Len(t, evs, 1, "events outlive the user")
}

func TestDisableUserRevokesSessions(t *testing.T) {
	s, _ := openManual(t)
	ctx := context.Background()
	u := mustUser(t, s, api.ProviderLocal, "alice", api.RoleViewer)
	other := mustUser(t, s, api.ProviderLocal, "bob", api.RoleViewer)
	for _, id := range []string{"a", "b"} {
		_, err := s.CreateSession(ctx, NewSession{IDHash: ids.HashToken(id), UserID: u.ID, MaxAge: time.Hour})
		require.NoError(t, err)
	}
	_, err := s.CreateSession(ctx, NewSession{IDHash: ids.HashToken("c"), UserID: other.ID, MaxAge: time.Hour})
	require.NoError(t, err)

	n, err := s.DisableUser(ctx, u.ID)
	require.NoError(t, err)
	require.EqualValues(t, 2, n)
	got, err := s.GetUser(ctx, u.ID)
	require.NoError(t, err)
	require.True(t, got.Disabled)
	_, err = s.GetSession(ctx, ids.HashToken("a"), time.Hour)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = s.GetSession(ctx, ids.HashToken("c"), time.Hour)
	require.NoError(t, err, "other users keep their sessions")

	_, err = s.DisableUser(ctx, "u-zzzzzzzzzz")
	require.ErrorIs(t, err, ErrNotFound)

	// Inside a caller's transaction it joins that transaction.
	_, err = s.CreateSession(ctx, NewSession{IDHash: ids.HashToken("d"), UserID: other.ID, MaxAge: time.Hour})
	require.NoError(t, err)
	err = s.InTx(ctx, func(tx *Tx) error {
		if _, err := tx.DisableUser(ctx, other.ID); err != nil {
			return err
		}
		return ErrConflict
	})
	require.ErrorIs(t, err, ErrConflict)
	_, err = s.GetSession(ctx, ids.HashToken("d"), time.Hour)
	require.NoError(t, err, "rolled back with the caller")
}
