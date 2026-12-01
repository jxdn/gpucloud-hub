package billing

import (
	"strings"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
)

func reportItems() []Item {
	ivs := []Interval{
		{Kind: api.PriceKindGPU, PodID: "p1", PodName: "train", OwnerID: "u1", ClusterID: "c1", Model: "H100", Units: 2,
			Start: utc("2026-11-30T15:00:00Z"), End: tp(utc("2026-11-30T17:00:00Z"))},
		{Kind: api.PriceKindDisk, PodID: "p1", PodName: "train", OwnerID: "u1", ClusterID: "c1", Units: 730,
			Start: utc("2026-11-30T15:00:00Z"), End: tp(utc("2026-11-30T17:00:00Z"))},
		{Kind: api.PriceKindGPU, PodID: "p2", PodName: "=evil", OwnerID: "u2", ClusterID: "c1", Model: "A100", Units: 1,
			Start: utc("2026-12-01T00:00:00Z"), End: tp(utc("2026-12-01T00:20:00Z"))},
	}
	prices := []api.BillingPrice{
		gpuPrice(1, "H100", 2_500_000, "2026-01-01T00:00:00Z"),
		diskPrice(2, 100_000, "2026-01-01T00:00:00Z"),
	}
	return Split(ivs, prices, Options{Loc: sgt, Now: utc("2026-12-31T00:00:00Z")})
}

var testNames = Names{
	Users:    map[string]UserInfo{"u1": {Name: "alice", BillingCode: "CS-1"}},
	Clusters: map[string]string{"c1": "edge"},
}

func TestRows(t *testing.T) {
	items := reportItems()
	rows := Rows(items, []api.BillingGroupBy{api.BillingByMonth, api.BillingByUser}, testNames)
	// 2026-11: alice gpu, alice disk; 2026-12: alice gpu, alice disk, u2 gpu (unpriced)
	if len(rows) != 5 {
		t.Fatalf("rows = %+v", rows)
	}
	r := rows[0]
	if r.Period != "2026-11" || r.UserName != "alice" || r.BillingCode != "CS-1" || r.Kind != api.PriceKindDisk {
		t.Errorf("row 0 = %+v", r)
	}
	g := rows[1]
	if g.Kind != api.PriceKindGPU || g.Quantity != 2 || g.CostMicros != 5_000_000 || g.Unpriced {
		t.Errorf("row 1 = %+v", g)
	}
	last := rows[4]
	if last.UserName != "u2" || !last.Unpriced || last.CostMicros != 0 {
		t.Errorf("row 4 = %+v (name falls back to ID)", last)
	}
	byPod := Rows(items, []api.BillingGroupBy{api.BillingByPod, api.BillingByCluster}, testNames)
	if len(byPod) != 3 || byPod[0].PodName != "=evil" || byPod[0].ClusterName != "edge" || byPod[0].Period != "" {
		t.Errorf("by pod = %+v", byPod)
	}
	if Total(items) != 10_000_000+200_000 {
		t.Errorf("total = %d", Total(items))
	}
}

func TestStatementLines(t *testing.T) {
	// 1 GPU-hour at 0.004999 + 1 at 0.000001 → micros 5000 → 1 cent (half up)
	items := []Item{
		{Kind: api.PriceKindGPU, OwnerID: "u1", CostMicros: 4_999, Priced: true},
		{Kind: api.PriceKindGPU, OwnerID: "u1", CostMicros: 1, Priced: true},
		{Kind: api.PriceKindDisk, OwnerID: "u1", CostMicros: 14_999, Priced: true}, // 1.4999 → 1
		{Kind: api.PriceKindGPU, OwnerID: "u2", Priced: false},
	}
	lines, total := StatementLines(items, testNames)
	if len(lines) != 2 || lines[0].UserName != "alice" || lines[0].GPUCents != 1 || lines[0].DiskCents != 1 ||
		lines[0].TotalCents != 2 || lines[0].BillingCode != "CS-1" {
		t.Errorf("lines = %+v", lines)
	}
	if !lines[1].Unpriced || total != 2 {
		t.Errorf("u2 = %+v total %d", lines[1], total)
	}
	if empty, _ := StatementLines(nil, testNames); empty == nil {
		t.Error("nil lines; want empty for JSON []")
	}
}

func TestWriteCSV(t *testing.T) {
	var b strings.Builder
	if err := WriteCSV(&b, reportItems(), testNames, "USD"); err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		strings.Join(CSVHeader, ","),
		"2026-11,alice,CS-1,p1,train,edge,disk,,730,2026-11-30T15:00:00Z,2026-11-30T16:00:00Z,1.000000,0.10,0.10,USD,false",
		"2026-11,alice,CS-1,p1,train,edge,gpu,H100,2,2026-11-30T15:00:00Z,2026-11-30T16:00:00Z,2.000000,2.50,5.00,USD,false",
		"2026-12,alice,CS-1,p1,train,edge,disk,,730,2026-11-30T16:00:00Z,2026-11-30T17:00:00Z,1.000000,0.10,0.10,USD,false",
		"2026-12,alice,CS-1,p1,train,edge,gpu,H100,2,2026-11-30T16:00:00Z,2026-11-30T17:00:00Z,2.000000,2.50,5.00,USD,false",
		"2026-12,u2,,p2,'=evil,edge,gpu,A100,1,2026-12-01T00:00:00Z,2026-12-01T00:20:00Z,0.333333,0.00,0.00,USD,true",
	}, "\n") + "\n"
	if b.String() != want {
		t.Errorf("csv =\n%s\nwant\n%s", b.String(), want)
	}
}
