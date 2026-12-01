package auth

import (
	"context"
	"errors"
	"fmt"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

// ErrNotLocalUser means the operation needs a user of the local provider:
// directory users' passwords and roles come from the directory (doc 10 §11).
// 409 conflict.
var ErrNotLocalUser = errors.New("this user is not a local user: their password and role come from their directory")

// errNoLocalProvider is an internal error: password management needs the
// local provider registered with the Service.
var errNoLocalProvider = errors.New("auth: the local provider is not registered")

// ---------- own password ----------

// ChangePassword sets a local user's new password after checking the current
// one (doc 10 §4.3, §6). It clears must_change_password, deletes all the
// user's other sessions (keeping the principal's own, if it is a session) and
// records auth.password_changed.
//
// Errors, in the order checked: ErrNotLocalUser; *api.ValidationError (field
// newPassword) when the new password fails the policy (§4.1); *RateLimitError,
// from the same per-(user, IP) and per-IP budgets as login, so a stolen
// session can't be used to guess the password; ErrInvalidCredentials for a
// wrong current password, after the failed-login delay.
func (s *Service) ChangePassword(ctx context.Context, p *Principal, current, next, ip string) error {
	if p == nil {
		return ErrUnauthenticated
	}
	if p.ProviderID != api.ProviderLocal {
		return ErrNotLocalUser
	}
	if s.local == nil {
		return errNoLocalProvider
	}
	// The policy first: it reveals nothing about the current password, and
	// retries while choosing a new one shouldn't use up the attempt budget.
	if err := CheckPassword(p.Username, next); err != nil {
		return policyFieldError("newPassword", err)
	}
	if ok, wait := s.limiter.Allow(p.Username, ip); !ok {
		return &RateLimitError{RetryAfter: wait}
	}
	u, err := s.store.GetUser(ctx, p.UserID)
	if errors.Is(err, store.ErrNotFound) {
		return ErrUnauthenticated // deleted since authentication
	}
	if err != nil {
		return fmt.Errorf("auth: change password: %w", err)
	}
	ok := false
	if u.PasswordHash != "" && current != "" {
		ok, _, err = s.local.hasher.Verify(u.PasswordHash, current)
		if err != nil {
			return fmt.Errorf("auth: change password: stored hash of user %s: %w", u.ID, err)
		}
	} else {
		s.local.hasher.VerifyDummy(current)
	}
	if !ok {
		s.opts.FailDelay(ctx)
		return ErrInvalidCredentials
	}
	hash, err := s.local.hasher.Hash(next)
	if err != nil {
		return fmt.Errorf("auth: change password: %w", err)
	}
	keep := ""
	if p.AuthMethod == MethodSession {
		keep = p.SessionIDHash
	}
	err = s.store.InTx(ctx, func(tx *store.Tx) error {
		if err := tx.SetUserPassword(ctx, u.ID, hash, false); err != nil {
			return err
		}
		if _, err := tx.DeleteUserSessions(ctx, u.ID, keep); err != nil {
			return err
		}
		_, err := tx.AddEvent(ctx, api.Event{
			Type: store.EventAuthPasswordChanged, Message: "password changed", Actor: p.Actor(), IP: ip,
		})
		return err
	})
	if err != nil {
		return fmt.Errorf("auth: change password: %w", err)
	}
	return nil
}

// policyFieldError turns a *PolicyError into a validation error on field.
func policyFieldError(field string, err error) error {
	var pe *PolicyError
	if errors.As(err, &pe) {
		return &api.ValidationError{Fields: []api.FieldError{{Field: field, Message: pe.Error()}}}
	}
	return err
}

// ---------- admin operations on users (doc 10 §4.4) ----------

// CreateLocalUser creates a local user from a request that passed Validate,
// with must_change_password set. An empty TemporaryPassword is generated. It
// returns the user and the temporary password, to be shown once, and records
// auth.user_created with actor and ip.
//
// Errors: *api.ValidationError (field temporaryPassword) when the given
// password fails the policy; store.ErrConflict when the username is taken.
func (s *Service) CreateLocalUser(ctx context.Context, req api.CreateUserRequest, actor, ip string) (store.User, string, error) {
	if s.local == nil {
		return store.User{}, "", errNoLocalProvider
	}
	username := api.NormalizeUsername(req.Username)
	password := req.TemporaryPassword
	if password == "" {
		password = GeneratePassword()
	} else if err := CheckPassword(username, password); err != nil {
		return store.User{}, "", policyFieldError("temporaryPassword", err)
	}
	hash, err := s.local.hasher.Hash(password)
	if err != nil {
		return store.User{}, "", fmt.Errorf("auth: create user: %w", err)
	}
	var u store.User
	err = s.store.InTx(ctx, func(tx *store.Tx) error {
		var err error
		u, err = tx.CreateUser(ctx, store.NewUser{
			ID: ids.NewUserID(), ProviderID: api.ProviderLocal, Username: username,
			Email: req.Email, DisplayName: req.DisplayName, Role: req.Role,
			PasswordHash: hash, MustChangePassword: true,
		})
		if err != nil {
			return err
		}
		_, err = tx.AddEvent(ctx, api.Event{
			Type:    store.EventAuthUserCreated,
			Message: fmt.Sprintf("user %s created with role %s", store.UserActor(u.ProviderID, u.Username), u.Role),
			Actor:   actor, IP: ip,
		})
		return err
	})
	if err != nil {
		return store.User{}, "", fmt.Errorf("auth: create user: %w", err)
	}
	return u, password, nil
}

// UpdateUser applies a request that passed Validate (doc 10 §4.4, §6):
//   - a role change is refused for non-local users (ErrNotLocalUser), deletes
//     all the user's sessions and records auth.role_changed;
//   - disabling deletes all the user's sessions; disabling or enabling records
//     auth.user_updated.
//
// Fields equal to the current value change nothing. The whole update is one
// transaction, refused with ErrLastAdmin if it would leave no enabled local
// admin. Unknown users are store.ErrNotFound.
func (s *Service) UpdateUser(ctx context.Context, userID string, req api.UpdateUserRequest, actor, ip string) (store.User, error) {
	var out store.User
	err := s.store.InTx(ctx, func(tx *store.Tx) error {
		u, err := tx.GetUser(ctx, userID)
		if err != nil {
			return err
		}
		role, disabled := u.Role, u.Disabled
		if req.Role != nil {
			if *req.Role != u.Role && u.ProviderID != api.ProviderLocal {
				return ErrNotLocalUser
			}
			role = *req.Role
		}
		if req.Disabled != nil {
			disabled = *req.Disabled
		}
		if err := guardLastAdmin(ctx, tx, u, role, disabled); err != nil {
			return err
		}
		who := store.UserActor(u.ProviderID, u.Username)

		if role != u.Role {
			if err := tx.SetUserRole(ctx, u.ID, role); err != nil {
				return err
			}
			if _, err := tx.DeleteUserSessions(ctx, u.ID, ""); err != nil {
				return err
			}
			if _, err := tx.AddEvent(ctx, api.Event{
				Type:    store.EventAuthRoleChanged,
				Message: fmt.Sprintf("user %s role changed from %s to %s", who, u.Role, role),
				Actor:   actor, IP: ip,
			}); err != nil {
				return err
			}
		}
		if disabled != u.Disabled {
			verb := "enabled"
			if disabled {
				verb = "disabled"
				_, err = tx.DisableUser(ctx, u.ID)
			} else {
				err = tx.SetUserDisabled(ctx, u.ID, false)
			}
			if err != nil {
				return err
			}
			if _, err := tx.AddEvent(ctx, api.Event{
				Type: store.EventAuthUserUpdated, Message: "user " + who + " " + verb, Actor: actor, IP: ip,
			}); err != nil {
				return err
			}
		}
		if req.BillingCode != nil && *req.BillingCode != u.BillingCode {
			if err := tx.SetUserBillingCode(ctx, u.ID, *req.BillingCode); err != nil {
				return err
			}
			msg := fmt.Sprintf("user %s billing code set to %q", who, *req.BillingCode)
			if *req.BillingCode == "" {
				msg = "user " + who + " billing code cleared"
			}
			if _, err := tx.AddEvent(ctx, api.Event{
				Type: store.EventAuthUserUpdated, Message: msg, Actor: actor, IP: ip,
			}); err != nil {
				return err
			}
		}
		out, err = tx.GetUser(ctx, u.ID)
		return err
	})
	if errors.Is(err, ErrLastAdmin) || errors.Is(err, ErrNotLocalUser) {
		return store.User{}, err
	}
	if err != nil {
		return store.User{}, fmt.Errorf("auth: update user: %w", err)
	}
	return out, nil
}

// SetUserDisabled disables or enables a user: UpdateUser with only Disabled.
func (s *Service) SetUserDisabled(ctx context.Context, userID string, disabled bool, actor, ip string) (store.User, error) {
	return s.UpdateUser(ctx, userID, api.UpdateUserRequest{Disabled: &disabled}, actor, ip)
}

// ResetPassword gives a local user a new generated temporary password, sets
// must_change_password, deletes all their sessions and records
// auth.password_reset (doc 10 §4.4, §6). The password is returned to be shown
// once. Errors: store.ErrNotFound, ErrNotLocalUser.
func (s *Service) ResetPassword(ctx context.Context, userID, actor, ip string) (string, error) {
	if s.local == nil {
		return "", errNoLocalProvider
	}
	password := GeneratePassword()
	hash, err := s.local.hasher.Hash(password)
	if err != nil {
		return "", fmt.Errorf("auth: reset password: %w", err)
	}
	err = s.store.InTx(ctx, func(tx *store.Tx) error {
		u, err := tx.GetUser(ctx, userID)
		if err != nil {
			return err
		}
		if u.ProviderID != api.ProviderLocal {
			return ErrNotLocalUser
		}
		if err := tx.SetUserPassword(ctx, u.ID, hash, true); err != nil {
			return err
		}
		if _, err := tx.DeleteUserSessions(ctx, u.ID, ""); err != nil {
			return err
		}
		_, err = tx.AddEvent(ctx, api.Event{
			Type:    store.EventAuthPasswordReset,
			Message: "password reset for user " + store.UserActor(u.ProviderID, u.Username),
			Actor:   actor, IP: ip,
		})
		return err
	})
	if errors.Is(err, ErrNotLocalUser) {
		return "", err
	}
	if err != nil {
		return "", fmt.Errorf("auth: reset password: %w", err)
	}
	return password, nil
}

// DeleteUser deletes a user with their sessions and tokens and records
// auth.user_deleted (doc 10 §4.4). Admins may delete themselves; like any
// deletion it is refused with ErrLastAdmin when it would leave no enabled
// local admin. Unknown users are store.ErrNotFound.
func (s *Service) DeleteUser(ctx context.Context, userID, actor, ip string) error {
	err := s.store.InTx(ctx, func(tx *store.Tx) error {
		u, err := tx.GetUser(ctx, userID)
		if err != nil {
			return err
		}
		if err := guardLastAdmin(ctx, tx, u, "", true); err != nil {
			return err
		}
		if err := tx.DeleteUser(ctx, u.ID); err != nil {
			return err
		}
		_, err = tx.AddEvent(ctx, api.Event{
			Type:    store.EventAuthUserDeleted,
			Message: "user " + store.UserActor(u.ProviderID, u.Username) + " deleted",
			Actor:   actor, IP: ip,
		})
		return err
	})
	if errors.Is(err, ErrLastAdmin) {
		return err
	}
	if err != nil {
		return fmt.Errorf("auth: delete user: %w", err)
	}
	return nil
}

// guardLastAdmin returns ErrLastAdmin when u is an enabled local admin, would
// no longer be one with role and disabled, and is the only one (doc 10 §4.4).
func guardLastAdmin(ctx context.Context, tx *store.Tx, u store.User, role api.Role, disabled bool) error {
	isAdmin := func(r api.Role, off bool) bool {
		return u.ProviderID == api.ProviderLocal && r == api.RoleAdmin && !off
	}
	if !isAdmin(u.Role, u.Disabled) || isAdmin(role, disabled) {
		return nil
	}
	n, err := tx.CountEnabledLocalAdmins(ctx)
	if err != nil {
		return err
	}
	if n <= 1 {
		return ErrLastAdmin
	}
	return nil
}

// ---------- tokens ----------

// RevokeAPIToken deletes a token and records auth.token_revoked with actor
// and ip (doc 10 §7). Who may revoke it is checked by the route. Unknown
// tokens are store.ErrNotFound.
func (s *Service) RevokeAPIToken(ctx context.Context, tokenID, actor, ip string) error {
	err := s.store.InTx(ctx, func(tx *store.Tx) error {
		tok, err := tx.GetAPIToken(ctx, tokenID)
		if err != nil {
			return err
		}
		owner, err := tx.GetUser(ctx, tok.UserID)
		if err != nil {
			return err
		}
		if err := tx.DeleteAPIToken(ctx, tok.ID); err != nil {
			return err
		}
		_, err = tx.AddEvent(ctx, api.Event{
			Type:    store.EventAuthTokenRevoked,
			Message: "token " + tokenLabel(tok) + " of " + store.UserActor(owner.ProviderID, owner.Username) + " revoked",
			Actor:   actor, IP: ip,
		})
		return err
	})
	if err != nil {
		return fmt.Errorf("auth: revoke token: %w", err)
	}
	return nil
}
