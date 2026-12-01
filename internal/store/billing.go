package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/jxdn/gpucloud-api/api"
)

// Billing v1 (spec 13 §10.1): the append-only price list and the disk
// ledger. The GPU ledger is pod_gpu_intervals (pods.go).

// AddPrice appends a price and records billing.price_changed in the same
// transaction. EffectiveFrom must be set; the caller validated the request.
func (o ops) AddPrice(ctx context.Context, p api.BillingPrice, ip string) (api.BillingPrice, error) {
	p.CreatedAt = o.now().UTC().Truncate(timeResolution)
	err := o.atomic(ctx, func(tx *Tx) error {
		res, err := tx.db.ExecContext(ctx, `INSERT INTO billing_prices (kind, model, price_micros, effective_from, created_by, created_at)
			VALUES (?, ?, ?, ?, ?, ?)`, p.Kind, p.Model, p.PriceMicros, formatTime(p.EffectiveFrom), p.CreatedBy, formatTime(p.CreatedAt))
		if err != nil {
			return fmt.Errorf("store: add price: %w", err)
		}
		if p.ID, err = res.LastInsertId(); err != nil {
			return err
		}
		what, unit := "disk", "GiB-month"
		if p.Kind == api.PriceKindGPU {
			what, unit = "GPU "+string(p.Model), "GPU-hour"
		}
		_, err = tx.AddEvent(ctx, api.Event{
			Type: api.EventBillingPriceChanged, Actor: p.CreatedBy, IP: ip,
			Message: fmt.Sprintf("%s price set to %s per %s, effective %s", what, api.FormatMicros(p.PriceMicros), unit,
				p.EffectiveFrom.UTC().Format(time.RFC3339)),
		})
		return err
	})
	if err != nil {
		return api.BillingPrice{}, err
	}
	return p, nil
}

// ListPrices returns every price row, oldest effective first (ties: by ID).
func (o ops) ListPrices(ctx context.Context) ([]api.BillingPrice, error) {
	rows, err := o.db.QueryContext(ctx, `SELECT id, kind, model, price_micros, effective_from, created_by, created_at
		FROM billing_prices ORDER BY effective_from, id`)
	if err != nil {
		return nil, fmt.Errorf("store: list prices: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []api.BillingPrice{}
	for rows.Next() {
		var (
			p        api.BillingPrice
			from, at string
		)
		if err := rows.Scan(&p.ID, &p.Kind, &p.Model, &p.PriceMicros, &from, &p.CreatedBy, &at); err != nil {
			return nil, err
		}
		if p.EffectiveFrom, err = parseTime(from); err != nil {
			return nil, err
		}
		if p.CreatedAt, err = parseTime(at); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// DiskInterval is one row of the disk ledger.
type DiskInterval struct {
	ID        int64
	PodID     string
	PodName   string
	OwnerID   string
	ClusterID string
	SizeGiB   int
	StartedAt time.Time
	EndedAt   *time.Time // nil = open
}

// OpenPodDiskInterval opens a disk interval for the pod unless it has an
// open one, and reports whether it opened one.
func (o ops) OpenPodDiskInterval(ctx context.Context, iv DiskInterval) (bool, error) {
	res, err := o.db.ExecContext(ctx, `INSERT OR IGNORE INTO pod_disk_intervals
		(pod_id, pod_name, owner_id, cluster_id, size_gib, started_at) VALUES (?, ?, ?, ?, ?, ?)`,
		iv.PodID, iv.PodName, iv.OwnerID, iv.ClusterID, iv.SizeGiB, formatTime(iv.StartedAt))
	if err != nil {
		return false, fmt.Errorf("store: open disk interval %s: %w", iv.PodID, err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ClosePodDiskInterval ends the pod's open disk interval at at (never
// before it started). Without one it does nothing.
func (o ops) ClosePodDiskInterval(ctx context.Context, podID string, at time.Time) error {
	_, err := o.db.ExecContext(ctx, `UPDATE pod_disk_intervals SET ended_at = max(?, started_at)
		WHERE pod_id = ? AND ended_at IS NULL`, formatTime(at), podID)
	if err != nil {
		return fmt.Errorf("store: close disk interval %s: %w", podID, err)
	}
	return nil
}

// LedgerFilter selects ledger intervals that overlap [From, To). Zero
// times are open ends; empty strings match everything.
type LedgerFilter struct {
	OwnerID   string
	ClusterID string
	PodIDs    []string // nil: any pod; at most 500
	OpenOnly  bool
	From, To  time.Time
}

func (f LedgerFilter) where(start string) (string, []any) {
	q, args := ` WHERE 1 = 1`, []any{}
	if f.OwnerID != "" {
		q += ` AND owner_id = ?`
		args = append(args, f.OwnerID)
	}
	if f.ClusterID != "" {
		q += ` AND cluster_id = ?`
		args = append(args, f.ClusterID)
	}
	if f.PodIDs != nil {
		if len(f.PodIDs) == 0 {
			return ` WHERE 0`, nil
		}
		q += ` AND pod_id IN (?` + strings.Repeat(", ?", len(f.PodIDs)-1) + `)`
		for _, id := range f.PodIDs {
			args = append(args, id)
		}
	}
	if f.OpenOnly {
		q += ` AND ended_at IS NULL`
	}
	if !f.To.IsZero() {
		q += ` AND ` + start + ` < ?`
		args = append(args, formatTime(f.To))
	}
	if !f.From.IsZero() {
		q += ` AND (ended_at IS NULL OR ended_at > ?)`
		args = append(args, formatTime(f.From))
	}
	return q, args
}

// ListDiskIntervals returns the disk intervals f selects, by pod and start.
func (o ops) ListDiskIntervals(ctx context.Context, f LedgerFilter) ([]DiskInterval, error) {
	w, args := f.where("started_at")
	rows, err := o.db.QueryContext(ctx, `SELECT id, pod_id, pod_name, owner_id, cluster_id, size_gib, started_at, ended_at
		FROM pod_disk_intervals`+w+` ORDER BY pod_id, started_at, id`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list disk intervals: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []DiskInterval{}
	for rows.Next() {
		var (
			iv    DiskInterval
			start string
			end   sql.NullString
		)
		if err := rows.Scan(&iv.ID, &iv.PodID, &iv.PodName, &iv.OwnerID, &iv.ClusterID, &iv.SizeGiB, &start, &end); err != nil {
			return nil, err
		}
		if iv.StartedAt, err = parseTime(start); err != nil {
			return nil, err
		}
		if iv.EndedAt, err = parseOptionalTime(end); err != nil {
			return nil, err
		}
		out = append(out, iv)
	}
	return out, rows.Err()
}

// ListGPUIntervals returns the GPU intervals f selects, by pod and start.
func (o ops) ListGPUIntervals(ctx context.Context, f LedgerFilter) ([]PodInterval, error) {
	w, args := f.where("scheduled_at")
	rows, err := o.db.QueryContext(ctx, `SELECT pod_id, pod_uid, owner_id, cluster_id, node, gpus, scheduled_at, running_at, ended_at, model, pod_name
		FROM pod_gpu_intervals`+w+` ORDER BY pod_id, scheduled_at, pod_uid`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list gpu intervals: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []PodInterval{}
	for rows.Next() {
		var (
			iv           PodInterval
			sched        string
			running, end sql.NullString
		)
		if err := rows.Scan(&iv.PodID, &iv.PodUID, &iv.OwnerID, &iv.ClusterID, &iv.Node, &iv.GPUs,
			&sched, &running, &end, &iv.Model, &iv.PodName); err != nil {
			return nil, err
		}
		if iv.ScheduledAt, err = parseTime(sched); err != nil {
			return nil, err
		}
		if iv.RunningAt, err = parseOptionalTime(running); err != nil {
			return nil, err
		}
		if iv.EndedAt, err = parseOptionalTime(end); err != nil {
			return nil, err
		}
		out = append(out, iv)
	}
	return out, rows.Err()
}
