package store

import (
	"context"
	"crypto/rand"
	"fmt"
)

// secretLen is the size of a hub secret: 32 random bytes.
const secretLen = 32

// Secret returns the hub secret called name, creating it with 32 random
// bytes on first use. Every hub sharing the database gets the same value.
// Never log or return it.
func (o ops) Secret(ctx context.Context, name string) ([]byte, error) {
	var v []byte
	err := o.atomic(ctx, func(tx *Tx) error {
		fresh := make([]byte, secretLen)
		_, _ = rand.Read(fresh) // never fails (Go 1.24+)
		if _, err := tx.db.ExecContext(ctx, `INSERT OR IGNORE INTO hub_secrets (name, value, created_at) VALUES (?, ?, ?)`,
			name, fresh, formatTime(tx.now())); err != nil {
			return err
		}
		return tx.db.QueryRowContext(ctx, `SELECT value FROM hub_secrets WHERE name = ?`, name).Scan(&v)
	})
	if err != nil {
		return nil, fmt.Errorf("store: secret %s: %w", name, err)
	}
	return v, nil
}
