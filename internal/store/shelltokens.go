package store

import (
	"context"
	"fmt"
)

// DeleteEphemeralAPITokens deletes every ephemeral (web-shell) token and
// returns how many there were. Web shells live in the hub process, so at
// startup any such token was left by a hub that stopped without ending its
// shells (doc 10 §9.4: the token is deleted when the shell ends).
func (o ops) DeleteEphemeralAPITokens(ctx context.Context) (int64, error) {
	res, err := o.db.ExecContext(ctx, `DELETE FROM api_tokens WHERE ephemeral = 1`)
	if err != nil {
		return 0, fmt.Errorf("store: delete ephemeral tokens: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: delete ephemeral tokens: %w", err)
	}
	return n, nil
}
