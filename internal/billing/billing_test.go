package billing

import (
	"math"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
)

var sgt = func() *time.Location {
	l, err := time.LoadLocation("Asia/Singapore")
	if err != nil {
		panic(err)
	}
	return l
}()

func utc(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func tp(t time.Time) *time.Time { return &t }

func gpuPrice(id int64, model api.GPUModel, micros int64, from string) api.BillingPrice {
	return api.BillingPrice{ID: id, Kind: api.PriceKindGPU, Model: model, PriceMicros: micros, EffectiveFrom: utc(from)}
}

func diskPrice(id, micros int64, from string) api.BillingPrice {
	return api.BillingPrice{ID: id, Kind: api.PriceKindDisk, PriceMicros: micros, EffectiveFrom: utc(from)}
}

func TestCost(t *testing.T) {
	cases := []struct {
		name             string
		kind             api.PriceKind
		units, ms, price int64
		want             int64
	}{
		{"one GPU-hour", api.PriceKindGPU, 1, 3_600_000, 2_500_000, 2_500_000},
		{"two GPUs half hour", api.PriceKindGPU, 2, 1_800_000, 2_500_000, 2_500_000},
		{"half up", api.PriceKindGPU, 1, 1, 1_800_000, 1},    // 0.5 micro → 1
		{"below half", api.PriceKindGPU, 1, 1, 1_799_999, 0}, // 0.49… → 0
		{"disk 730h month", api.PriceKindDisk, 100, 730 * 3_600_000, 100_000, 10_000_000},
		{"disk one hour", api.PriceKindDisk, 730, 3_600_000, 1_000_000, 1_000_000},
		{"zero price", api.PriceKindGPU, 1, 3_600_000, 0, 0},
		{"huge exact", api.PriceKindGPU, 64, 400 * 24 * 3_600_000, api.MaxPriceMicros, 64 * 400 * 24 * api.MaxPriceMicros},
		{"saturates", api.PriceKindGPU, 1 << 20, 400 * 24 * 3_600_000, api.MaxPriceMicros, math.MaxInt64},
	}
	for _, c := range cases {
		if got := Cost(c.kind, c.units, c.ms, c.price); got != c.want {
			t.Errorf("%s: Cost = %d, want %d", c.name, got, c.want)
		}
	}
}

func TestSplit(t *testing.T) {
	h100 := api.GPUModel("H100")
	cases := []struct {
		name   string
		ivs    []Interval
		prices []api.BillingPrice
		o      Options
		want   []Item // compared on Month/Day/From/To/PriceMicros/Priced/CostMicros
	}{
		{
			name: "singapore month boundary at 16:00 UTC",
			ivs: []Interval{{Kind: api.PriceKindGPU, Model: h100, Units: 1,
				Start: utc("2026-11-30T15:00:00Z"), End: tp(utc("2026-11-30T17:00:00Z"))}},
			prices: []api.BillingPrice{gpuPrice(1, h100, 1_000_000, "2026-01-01T00:00:00Z")},
			o:      Options{Loc: sgt, Now: utc("2026-12-31T00:00:00Z")},
			want: []Item{
				{Month: "2026-11", From: utc("2026-11-30T15:00:00Z"), To: utc("2026-11-30T16:00:00Z"), PriceMicros: 1_000_000, Priced: true, CostMicros: 1_000_000},
				{Month: "2026-12", From: utc("2026-11-30T16:00:00Z"), To: utc("2026-11-30T17:00:00Z"), PriceMicros: 1_000_000, Priced: true, CostMicros: 1_000_000},
			},
		},
		{
			name: "price change mid interval",
			ivs: []Interval{{Kind: api.PriceKindGPU, Model: h100, Units: 2,
				Start: utc("2026-12-02T00:00:00Z"), End: tp(utc("2026-12-02T03:00:00Z"))}},
			prices: []api.BillingPrice{
				gpuPrice(1, h100, 1_000_000, "2026-01-01T00:00:00Z"),
				gpuPrice(2, h100, 3_000_000, "2026-12-02T01:00:00Z"),
			},
			o: Options{Loc: sgt, Now: utc("2026-12-31T00:00:00Z")},
			want: []Item{
				{Month: "2026-12", From: utc("2026-12-02T00:00:00Z"), To: utc("2026-12-02T01:00:00Z"), PriceMicros: 1_000_000, Priced: true, CostMicros: 2_000_000},
				{Month: "2026-12", From: utc("2026-12-02T01:00:00Z"), To: utc("2026-12-02T03:00:00Z"), PriceMicros: 3_000_000, Priced: true, CostMicros: 12_000_000},
			},
		},
		{
			name: "future price not applied; unpriced before first price; open ends at now",
			ivs:  []Interval{{Kind: api.PriceKindGPU, Model: h100, Units: 1, Start: utc("2026-12-02T00:00:00Z")}},
			prices: []api.BillingPrice{
				gpuPrice(1, h100, 1_000_000, "2026-12-02T01:00:00Z"),
				gpuPrice(2, h100, 9_000_000, "2026-12-03T00:00:00Z"),   // after now
				gpuPrice(3, "A100", 5_000_000, "2026-01-01T00:00:00Z"), // other model
			},
			o: Options{Loc: sgt, Now: utc("2026-12-02T02:00:00Z")},
			want: []Item{
				{Month: "2026-12", From: utc("2026-12-02T00:00:00Z"), To: utc("2026-12-02T01:00:00Z")},
				{Month: "2026-12", From: utc("2026-12-02T01:00:00Z"), To: utc("2026-12-02T02:00:00Z"), PriceMicros: 1_000_000, Priced: true, CostMicros: 1_000_000},
			},
		},
		{
			name: "disk over three months, clipped to range",
			ivs: []Interval{{Kind: api.PriceKindDisk, Units: 730,
				Start: utc("2026-09-15T00:00:00Z"), End: tp(utc("2026-12-15T00:00:00Z"))}},
			prices: []api.BillingPrice{diskPrice(1, 1_000_000, "2026-01-01T00:00:00Z")},
			o: Options{Loc: sgt, Now: utc("2026-12-31T00:00:00Z"),
				From: utc("2026-09-30T16:00:00Z"), To: utc("2026-11-30T16:00:00Z")},
			want: []Item{
				// October: 31 days × 24 h × 730 GiB × 1/730 per GiB-hour
				{Month: "2026-10", From: utc("2026-09-30T16:00:00Z"), To: utc("2026-10-31T16:00:00Z"), PriceMicros: 1_000_000, Priced: true, CostMicros: 31 * 24 * 1_000_000},
				{Month: "2026-11", From: utc("2026-10-31T16:00:00Z"), To: utc("2026-11-30T16:00:00Z"), PriceMicros: 1_000_000, Priced: true, CostMicros: 30 * 24 * 1_000_000},
			},
		},
		{
			name: "daily split",
			ivs: []Interval{{Kind: api.PriceKindGPU, Model: h100, Units: 1,
				Start: utc("2026-12-01T15:00:00Z"), End: tp(utc("2026-12-01T17:30:00Z"))}},
			prices: []api.BillingPrice{gpuPrice(1, h100, 1_000_000, "2026-01-01T00:00:00Z")},
			o:      Options{Loc: sgt, Now: utc("2026-12-31T00:00:00Z"), Daily: true},
			want: []Item{
				{Month: "2026-12", Day: "2026-12-01", From: utc("2026-12-01T15:00:00Z"), To: utc("2026-12-01T16:00:00Z"), PriceMicros: 1_000_000, Priced: true, CostMicros: 1_000_000},
				{Month: "2026-12", Day: "2026-12-02", From: utc("2026-12-01T16:00:00Z"), To: utc("2026-12-01T17:30:00Z"), PriceMicros: 1_000_000, Priced: true, CostMicros: 1_500_000},
			},
		},
		{
			name: "interval wholly outside range",
			ivs: []Interval{{Kind: api.PriceKindGPU, Model: h100, Units: 1,
				Start: utc("2026-10-01T00:00:00Z"), End: tp(utc("2026-10-02T00:00:00Z"))}},
			o: Options{Loc: sgt, Now: utc("2026-12-31T00:00:00Z"), From: utc("2026-11-01T00:00:00Z")},
		},
	}
	for _, c := range cases {
		got := Split(c.ivs, c.prices, c.o)
		if len(got) != len(c.want) {
			t.Errorf("%s: %d items, want %d: %+v", c.name, len(got), len(c.want), got)
			continue
		}
		for i, w := range c.want {
			g := got[i]
			if g.Month != w.Month || g.Day != w.Day || !g.From.Equal(w.From) || !g.To.Equal(w.To) ||
				g.PriceMicros != w.PriceMicros || g.Priced != w.Priced || g.CostMicros != w.CostMicros {
				t.Errorf("%s: item %d = %+v, want %+v", c.name, i, g, w)
			}
		}
	}
}

func TestCurrentPrices(t *testing.T) {
	now := utc("2026-12-01T00:00:00Z")
	prices := []api.BillingPrice{
		gpuPrice(1, "H100", 1, "2026-01-01T00:00:00Z"),
		gpuPrice(2, "H100", 2, "2026-06-01T00:00:00Z"),
		gpuPrice(3, "H100", 3, "2027-01-01T00:00:00Z"),
		diskPrice(4, 4, "2026-11-01T00:00:00Z"),
		diskPrice(5, 5, "2026-11-01T00:00:00Z"), // same time, later row wins
	}
	cur, up := CurrentPrices(prices, now)
	if len(cur) != 2 || cur[0].ID != 5 || cur[1].ID != 2 {
		t.Errorf("current = %+v", cur)
	}
	if len(up) != 1 || up[0].ID != 3 {
		t.Errorf("upcoming = %+v", up)
	}
	if p, ok := GPUPriceNow(prices, "H100", now); !ok || p != 2 {
		t.Errorf("GPUPriceNow = %d %v", p, ok)
	}
	if _, ok := GPUPriceNow(prices, "A100", now); ok {
		t.Error("A100 priced")
	}
}

func TestMonthRange(t *testing.T) {
	s, e, err := MonthRange("2026-12", sgt)
	if err != nil || !s.Equal(utc("2026-11-30T16:00:00Z")) || !e.Equal(utc("2026-12-31T16:00:00Z")) {
		t.Errorf("MonthRange = %v %v %v", s, e, err)
	}
	if _, _, err := MonthRange("2026-13", sgt); err == nil {
		t.Error("bad month accepted")
	}
}
