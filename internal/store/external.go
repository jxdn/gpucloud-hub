package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ExternalEndpoint is an external endpoint row (spec 12 §8). APIKey is
// write-only for the API: never return or log it.
type ExternalEndpoint struct {
	ID          string
	Name        string
	DisplayName string
	UpstreamURL string
	Model       string
	APIKey      string
	CreatedAt   time.Time
}

const externalSelect = `SELECT id, name, display_name, upstream_url, model, api_key, created_at FROM external_endpoints`

// CreateExternalEndpoint inserts e (CreatedAt is set here) and returns the
// stored row. ErrConflict if the name is taken.
func (o ops) CreateExternalEndpoint(ctx context.Context, e ExternalEndpoint) (ExternalEndpoint, error) {
	e.CreatedAt = o.now().UTC().Truncate(timeResolution)
	_, err := o.db.ExecContext(ctx, `INSERT INTO external_endpoints
		(id, name, display_name, upstream_url, model, api_key, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		e.ID, e.Name, e.DisplayName, e.UpstreamURL, e.Model, e.APIKey, formatTime(e.CreatedAt))
	if isUniqueViolation(err) {
		return ExternalEndpoint{}, fmt.Errorf("store: external endpoint %q: %w", e.Name, ErrConflict)
	}
	if err != nil {
		return ExternalEndpoint{}, fmt.Errorf("store: create external endpoint: %w", err)
	}
	return e, nil
}

// GetExternalEndpoint returns the external endpoint with this ID, or ErrNotFound.
func (o ops) GetExternalEndpoint(ctx context.Context, id string) (ExternalEndpoint, error) {
	e, err := scanExternal(o.db.QueryRowContext(ctx, externalSelect+` WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return ExternalEndpoint{}, fmt.Errorf("store: external endpoint %s: %w", id, ErrNotFound)
	}
	return e, err
}

// ListExternalEndpoints returns every external endpoint, sorted by name.
func (o ops) ListExternalEndpoints(ctx context.Context) ([]ExternalEndpoint, error) {
	rows, err := o.db.QueryContext(ctx, externalSelect+` ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("store: list external endpoints: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []ExternalEndpoint
	for rows.Next() {
		e, err := scanExternal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// DeleteExternalEndpoint removes an external endpoint, or returns ErrNotFound.
func (o ops) DeleteExternalEndpoint(ctx context.Context, id string) error {
	res, err := o.db.ExecContext(ctx, `DELETE FROM external_endpoints WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("store: delete external endpoint %s: %w", id, err)
	}
	return expectOne(res, "external endpoint", id)
}

func scanExternal(r rowScanner) (ExternalEndpoint, error) {
	var (
		e         ExternalEndpoint
		createdAt string
	)
	if err := r.Scan(&e.ID, &e.Name, &e.DisplayName, &e.UpstreamURL, &e.Model, &e.APIKey, &createdAt); err != nil {
		return ExternalEndpoint{}, err
	}
	var err error
	if e.CreatedAt, err = parseTime(createdAt); err != nil {
		return ExternalEndpoint{}, err
	}
	return e, nil
}
