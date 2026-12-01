// Package billing prices the GPU and disk ledgers (spec 13 §10.1). It is
// pure: the hub reads intervals and prices from the store and hands them in.
//
// Money is int64 micros of the hub's currency. A ledger interval is split at
// price changes and at month (or day) boundaries in the billing time zone;
// each piece costs units × duration × price, with
//   - GPU: price per GPU-hour, units = GPUs;
//   - disk: price per GiB-month of api.DiskMonthHours (730) hours, units = GiB.
//
// Each piece's cost is rounded half up to a micro, with exact integer maths;
// statements round each line half up to cents.
package billing

import (
	"cmp"
	"math"
	"math/big"
	"slices"
	"time"

	"github.com/jxdn/gpucloud-api/api"
)

// Interval is one ledger interval, GPU or disk.
type Interval struct {
	Kind      api.PriceKind
	PodID     string
	PodName   string
	OwnerID   string
	ClusterID string
	Model     api.GPUModel // gpu only
	Units     int64        // GPUs (gpu) or GiB (disk)
	Start     time.Time
	End       *time.Time // nil: open, counts up to now
}

// Item is a piece of an interval inside one period, at one price.
type Item struct {
	Kind        api.PriceKind
	PodID       string
	PodName     string
	OwnerID     string
	ClusterID   string
	Model       api.GPUModel
	Units       int64
	From, To    time.Time
	Month       string // api.BillingMonthFormat in the billing time zone
	Day         string // api.BillingDayFormat; set only when splitting daily
	PriceMicros int64  // the price in effect (0 when unpriced)
	Priced      bool
	Millis      int64 // To - From in milliseconds
	CostMicros  int64
}

// Options are what Split needs besides the intervals and prices.
type Options struct {
	Loc   *time.Location // billing time zone; month and day boundaries
	From  time.Time      // zero: no lower bound
	To    time.Time      // zero: Now
	Now   time.Time      // open intervals end here
	Daily bool           // split at days too (for by=day)
}

// Split cuts the intervals into items at price changes and period
// boundaries, within [From, To). Time with no price in effect is an item
// with Priced false and cost 0. Items come in interval order, then time.
func Split(ivs []Interval, prices []api.BillingPrice, o Options) []Item {
	to := o.To
	if to.IsZero() || to.After(o.Now) {
		to = o.Now
	}
	idx := indexPrices(prices)
	var out []Item
	for _, iv := range ivs {
		start, end := iv.Start, o.Now
		if iv.End != nil {
			end = *iv.End
		}
		if !o.From.IsZero() && start.Before(o.From) {
			start = o.From
		}
		if end.After(to) {
			end = to
		}
		list := idx[priceKey{iv.Kind, modelOf(iv)}]
		for t := start; t.Before(end); {
			next := end
			if b := nextBoundary(t, o.Loc, o.Daily); b.Before(next) {
				next = b
			}
			price, priced, change := priceAt(list, t)
			if !change.IsZero() && change.Before(next) {
				next = change
			}
			it := Item{
				Kind: iv.Kind, PodID: iv.PodID, PodName: iv.PodName, OwnerID: iv.OwnerID, ClusterID: iv.ClusterID,
				Model: iv.Model, Units: iv.Units, From: t, To: next,
				Month: t.In(o.Loc).Format(api.BillingMonthFormat), PriceMicros: price, Priced: priced,
				Millis: next.Sub(t).Milliseconds(),
			}
			if o.Daily {
				it.Day = t.In(o.Loc).Format(api.BillingDayFormat)
			}
			it.CostMicros = Cost(iv.Kind, iv.Units, it.Millis, price)
			out = append(out, it)
			t = next
		}
	}
	return out
}

// Cost is units × millis × price, per hour (gpu) or per 730-hour month
// (disk), rounded half up to a micro. Exact for any int64 inputs whose
// result fits; it saturates at math.MaxInt64.
func Cost(kind api.PriceKind, units, millis, priceMicros int64) int64 {
	if units <= 0 || millis <= 0 || priceMicros <= 0 {
		return 0
	}
	den := int64(3_600_000)
	if kind == api.PriceKindDisk {
		den *= api.DiskMonthHours
	}
	n := new(big.Int).Mul(big.NewInt(units), big.NewInt(millis))
	n.Mul(n, big.NewInt(priceMicros))
	n.Add(n, big.NewInt(den/2)) // half up
	n.Quo(n, big.NewInt(den))
	if !n.IsInt64() {
		return math.MaxInt64
	}
	return n.Int64()
}

// Quantity is an item total in its unit: GPU-hours or GiB-months.
func Quantity(kind api.PriceKind, unitMillis int64) float64 {
	h := float64(unitMillis) / 3_600_000
	if kind == api.PriceKindDisk {
		return h / api.DiskMonthHours
	}
	return h
}

// Total sums the items' costs.
func Total(items []Item) int64 {
	var sum int64
	for _, it := range items {
		sum += it.CostMicros
	}
	return sum
}

type priceKey struct {
	kind  api.PriceKind
	model api.GPUModel
}

func modelOf(iv Interval) api.GPUModel {
	if iv.Kind == api.PriceKindGPU {
		return iv.Model
	}
	return ""
}

// indexPrices groups prices by kind and model, by effective time (a later
// row with the same time supersedes an earlier one).
func indexPrices(prices []api.BillingPrice) map[priceKey][]api.BillingPrice {
	idx := map[priceKey][]api.BillingPrice{}
	for _, p := range prices {
		k := priceKey{p.Kind, p.Model}
		if p.Kind == api.PriceKindDisk {
			k.model = ""
		}
		idx[k] = append(idx[k], p)
	}
	for _, list := range idx {
		slices.SortStableFunc(list, func(a, b api.BillingPrice) int {
			return cmp.Or(a.EffectiveFrom.Compare(b.EffectiveFrom), cmp.Compare(a.ID, b.ID))
		})
	}
	return idx
}

// priceAt is the price in effect at t, whether there is one, and when the
// next change after t takes effect (zero: none).
func priceAt(list []api.BillingPrice, t time.Time) (micros int64, priced bool, next time.Time) {
	for _, p := range list {
		if p.EffectiveFrom.After(t) {
			return micros, priced, p.EffectiveFrom
		}
		micros, priced = p.PriceMicros, true
	}
	return micros, priced, time.Time{}
}

// nextBoundary is the next month (or day) start after t in loc.
func nextBoundary(t time.Time, loc *time.Location, daily bool) time.Time {
	l := t.In(loc)
	if daily {
		return time.Date(l.Year(), l.Month(), l.Day()+1, 0, 0, 0, 0, loc)
	}
	return time.Date(l.Year(), l.Month()+1, 1, 0, 0, 0, 0, loc)
}

// MonthRange is [start, end) of a month ("2026-12") in loc.
func MonthRange(month string, loc *time.Location) (time.Time, time.Time, error) {
	t, err := time.ParseInLocation(api.BillingMonthFormat, month, loc)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	return t, time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, loc), nil
}

// CurrentPrices splits prices into those in effect at now (one per kind and
// model) and those effective later.
func CurrentPrices(prices []api.BillingPrice, now time.Time) (current, upcoming []api.BillingPrice) {
	idx := indexPrices(prices)
	keys := make([]priceKey, 0, len(idx))
	for k := range idx {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b priceKey) int { return cmp.Or(cmp.Compare(a.kind, b.kind), cmp.Compare(a.model, b.model)) })
	for _, k := range keys {
		var cur *api.BillingPrice
		for _, p := range idx[k] {
			if p.EffectiveFrom.After(now) {
				upcoming = append(upcoming, p)
				continue
			}
			cur = &p
		}
		if cur != nil {
			current = append(current, *cur)
		}
	}
	return current, upcoming
}

// GPUPriceNow is the GPU-hour price of model at now, if one is set.
func GPUPriceNow(prices []api.BillingPrice, model api.GPUModel, now time.Time) (int64, bool) {
	micros, ok, _ := priceAt(indexPrices(prices)[priceKey{api.PriceKindGPU, model}], now)
	return micros, ok
}
