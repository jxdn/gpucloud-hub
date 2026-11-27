package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

// BootstrapUsername is the local admin created on first start (doc 10 §4.2).
const BootstrapUsername = "admin"

// BootstrapEnv is the variable that sets the bootstrap admin's password.
const BootstrapEnv = "HUB_BOOTSTRAP_ADMIN_PASSWORD"

// Bootstrap makes sure an enabled local admin exists (doc 10 §4.2). When there
// is none, it creates the user "admin":
//   - with envPassword (HUB_BOOTSTRAP_ADMIN_PASSWORD) when set, and
//     must_change_password = 0 because the operator chose it;
//   - otherwise with a generated 20-character password, logged once at WARN,
//     and must_change_password = 1.
//
// It is idempotent: once an enabled local admin exists it changes nothing,
// and it never touches an existing user's password. A set envPassword that
// fails the password policy is an error even then, so a weak value is never
// left in the environment unnoticed; the hub refuses to start on any error.
// The returned bool reports whether the admin was created.
func (l *Local) Bootstrap(ctx context.Context, envPassword string) (bool, error) {
	if envPassword != "" {
		if err := CheckPassword(BootstrapUsername, envPassword); err != nil {
			return false, fmt.Errorf("%s: %w", BootstrapEnv, err)
		}
	}

	password, generated := envPassword, envPassword == ""
	created := false
	err := l.store.InTx(ctx, func(tx *store.Tx) error {
		n, err := tx.CountEnabledLocalAdmins(ctx)
		if err != nil || n > 0 {
			return err
		}
		if generated {
			password = GeneratePassword()
		}
		hash, err := l.hasher.Hash(password)
		if err != nil {
			return err
		}
		_, err = tx.CreateUser(ctx, store.NewUser{
			ID:                 ids.NewUserID(),
			ProviderID:         api.ProviderLocal,
			Username:           BootstrapUsername,
			Role:               api.RoleAdmin,
			PasswordHash:       hash,
			MustChangePassword: generated,
		})
		if errors.Is(err, store.ErrConflict) {
			return fmt.Errorf("auth: no enabled local admin exists, but a local user %q does (disabled or not an admin); "+
				"re-enable it or make it an admin in the database, the hub will not overwrite it", BootstrapUsername)
		}
		if err != nil {
			return err
		}
		if _, err := tx.AddEvent(ctx, api.Event{
			Type:    store.EventAuthBootstrapAdmin,
			Message: "bootstrap admin created: username=" + BootstrapUsername,
			Actor:   store.ActorSystem,
		}); err != nil {
			return err
		}
		created = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("auth: bootstrap admin: %w", err)
	}

	switch {
	case created && generated:
		// The one place a password is logged, by design (doc 10 §4.2): there is
		// no other way to hand the operator the first admin password.
		l.log.WarnContext(ctx, "bootstrap admin created: username="+BootstrapUsername+" password="+password+" (change it on first login)")
	case created:
		l.log.InfoContext(ctx, "bootstrap admin created with the password from "+BootstrapEnv,
			slog.String("username", BootstrapUsername))
	case envPassword != "":
		l.log.InfoContext(ctx, "an enabled local admin exists: "+BootstrapEnv+" is ignored and no password was changed")
	}
	return created, nil
}
