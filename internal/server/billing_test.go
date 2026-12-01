package server

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-api/api"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func ptime(t time.Time) *time.Time { return &t }

// seedBilling prices H100 at 2.00 per GPU-hour and disk at 0.73 per
// GiB-month (0.001 per GiB-hour), and gives alice 2 H100 and 100 GiB for
// 3 hours and bob 1 unpriced A100 for an hour, in November 2026.
func seedBilling(t *testing.T, h *podHub, bobID string) {
	t.Helper()
	ctx := context.Background()
	_, err := h.st.AddPrice(ctx, api.BillingPrice{Kind: api.PriceKindGPU, Model: "H100", PriceMicros: 2_000_000,
		EffectiveFrom: at("2026-01-01T00:00:00Z"), CreatedBy: "local:admin"}, "")
	require.NoError(t, err)
	_, err = h.st.AddPrice(ctx, api.BillingPrice{Kind: api.PriceKindDisk, PriceMicros: 730_000,
		EffectiveFrom: at("2026-01-01T00:00:00Z"), CreatedBy: "local:admin"}, "")
	require.NoError(t, err)
	start, end := at("2026-11-10T00:00:00Z"), at("2026-11-10T03:00:00Z")
	_, err = h.st.OpenPodInterval(ctx, store.PodInterval{PodID: "p-alice", PodUID: "uid-a", OwnerID: h.alice.ID, ClusterID: h.cluster.ID,
		GPUs: 2, ScheduledAt: start, EndedAt: &end, Model: "H100", PodName: "train"})
	require.NoError(t, err)
	_, err = h.st.OpenPodDiskInterval(ctx, store.DiskInterval{PodID: "p-alice", PodName: "train", OwnerID: h.alice.ID,
		ClusterID: h.cluster.ID, SizeGiB: 100, StartedAt: start})
	require.NoError(t, err)
	require.NoError(t, h.st.ClosePodDiskInterval(ctx, "p-alice", end))
	_, err = h.st.OpenPodInterval(ctx, store.PodInterval{PodID: "p-bob", PodUID: "uid-b", OwnerID: bobID, ClusterID: h.cluster.ID,
		GPUs: 1, ScheduledAt: start, EndedAt: ptime(start.Add(time.Hour)), Model: "A100", PodName: "eval"})
	require.NoError(t, err)
}

func userID(t *testing.T, h *podHub, name string) string {
	t.Helper()
	users, err := h.st.ListUsers(context.Background())
	require.NoError(t, err)
	for _, u := range users {
		if u.Username == name {
			return u.ID
		}
	}
	t.Fatalf("no user %s", name)
	return ""
}

const novRange = "from=2026-11-01&to=2026-12-01"

func TestBillingUsageAndScopes(t *testing.T) {
	h := newPodHub(t)
	bob := userID(t, h, "bob")
	seedBilling(t, h, bob)

	// alice: her own only, ?user= forced.
	resp := h.as(t, "alice", http.MethodGet, "/api/v1/billing/usage?by=user,model&"+novRange, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	u := decode[api.BillingUsageResponse](t, resp)
	require.Equal(t, "USD", u.Currency)
	require.Equal(t, "Asia/Singapore", u.TimeZone)
	require.Len(t, u.Rows, 2)
	require.Equal(t, api.PriceKindDisk, u.Rows[0].Kind)
	require.InDelta(t, 300.0/730, u.Rows[0].Quantity, 1e-9) // GiB-months
	require.Equal(t, int64(300_000), u.Rows[0].CostMicros)
	require.Equal(t, api.PriceKindGPU, u.Rows[1].Kind)
	require.Equal(t, api.GPUModel("H100"), u.Rows[1].Model)
	require.InDelta(t, 6.0, u.Rows[1].Quantity, 1e-9) // GPU-hours
	require.Equal(t, int64(12_000_000), u.Rows[1].CostMicros)
	require.Equal(t, "alice", u.Rows[1].UserName)
	require.Equal(t, int64(12_300_000), u.TotalCostMicros)

	require.Equal(t, http.StatusOK, h.as(t, "alice", http.MethodGet, "/api/v1/billing/usage?user="+h.alice.ID, "").StatusCode)
	for _, path := range []string{"/api/v1/billing/usage?user=" + bob, "/api/v1/billing/usage/export.csv?user=" + bob,
		"/api/v1/billing/statements?user=" + bob} {
		require.Equal(t, http.StatusForbidden, h.as(t, "alice", http.MethodGet, path, "").StatusCode, path)
	}
	require.Equal(t, http.StatusForbidden, h.as(t, "viewer", http.MethodGet, "/api/v1/billing/usage", "").StatusCode)
	require.Equal(t, http.StatusBadRequest, h.as(t, "alice", http.MethodGet, "/api/v1/billing/usage?by=day,month", "").StatusCode)

	// admin: everyone, or one user.
	u = decode[api.BillingUsageResponse](t, h.as(t, "admin", http.MethodGet, "/api/v1/billing/usage?by=user&kind=gpu&"+novRange, ""))
	require.Len(t, u.Rows, 2)
	require.Equal(t, "bob", u.Rows[1].UserName)
	require.True(t, u.Rows[1].Unpriced)
	require.Zero(t, u.Rows[1].CostMicros)
	u = decode[api.BillingUsageResponse](t, h.as(t, "admin", http.MethodGet, "/api/v1/billing/usage?by=pod,cluster&user="+bob+"&"+novRange, ""))
	require.Len(t, u.Rows, 1)
	require.Equal(t, "eval", u.Rows[0].PodName)
	require.Equal(t, "edge-1", u.Rows[0].ClusterName)

	// by=day: the Singapore day of 2026-11-10T00:00Z.
	u = decode[api.BillingUsageResponse](t, h.as(t, "alice", http.MethodGet, "/api/v1/billing/usage?by=day&kind=gpu&"+novRange, ""))
	require.Len(t, u.Rows, 1)
	require.Equal(t, "2026-11-10", u.Rows[0].Period)
}

func TestBillingExportAndStatement(t *testing.T) {
	h := newPodHub(t)
	bob := userID(t, h, "bob")
	seedBilling(t, h, bob)

	resp := h.as(t, "admin", http.MethodPatch, "/api/v1/users/"+h.alice.ID, `{"billingCode":"CS-42"}`)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "CS-42", decode[api.User](t, resp).BillingCode)
	evs := h.events(t, store.EventAuthUserUpdated)
	require.Equal(t, `user local:alice billing code set to "CS-42"`, evs[0].Message)
	require.Equal(t, http.StatusBadRequest, h.as(t, "admin", http.MethodPatch, "/api/v1/users/"+h.alice.ID, `{"billingCode":"bad\ncode"}`).StatusCode)

	resp = h.as(t, "alice", http.MethodGet, "/api/v1/billing/usage/export.csv?"+novRange, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "text/csv; charset=utf-8", resp.Header.Get("Content-Type"))
	require.Contains(t, resp.Header.Get("Content-Disposition"), `filename="billing-2026-11-01-2026-12-01.csv"`)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	require.Len(t, lines, 3)
	require.Equal(t, "2026-11,alice,CS-42,p-alice,train,edge-1,gpu,H100,2,2026-11-10T00:00:00Z,2026-11-10T03:00:00Z,6.000000,2.00,12.00,USD,false", lines[2])

	resp = h.as(t, "admin", http.MethodGet, "/api/v1/billing/statements?month=2026-11", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	st := decode[api.Statement](t, resp)
	require.True(t, st.Final)
	require.Equal(t, int64(1230), st.TotalCents)
	require.Equal(t, []api.StatementLine{
		{UserID: h.alice.ID, UserName: "alice", BillingCode: "CS-42", GPUCents: 1200, DiskCents: 30, TotalCents: 1230},
		{UserID: bob, UserName: "bob", Unpriced: true},
	}, st.Users)

	st = decode[api.Statement](t, h.as(t, "bob", http.MethodGet, "/api/v1/billing/statements?month=2026-11", ""))
	require.Len(t, st.Users, 1)
	require.Equal(t, bob, st.Users[0].UserID)
	st = decode[api.Statement](t, h.as(t, "alice", http.MethodGet, "/api/v1/billing/statements?month=2026-10", ""))
	require.Empty(t, st.Users)
	require.NotNil(t, st.Users)
	for _, m := range []string{"2026-1", "2026-13", "nope", "2999-01"} {
		require.Equal(t, http.StatusBadRequest, h.as(t, "alice", http.MethodGet, "/api/v1/billing/statements?month="+m, "").StatusCode, m)
	}
	st = decode[api.Statement](t, h.as(t, "alice", http.MethodGet, "/api/v1/billing/statements", ""))
	require.False(t, st.Final, "this month is not over")
}

func TestBillingPrices(t *testing.T) {
	h := newPodHub(t)
	seedBilling(t, h, userID(t, h, "bob"))

	resp := h.as(t, "admin", http.MethodPost, "/api/v1/billing/prices", `{"kind":"gpu","model":"H100","priceMicros":3000000}`)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	p := decode[api.BillingPrice](t, resp)
	require.Equal(t, "local:admin", p.CreatedBy)
	require.WithinDuration(t, time.Now(), p.EffectiveFrom, time.Minute)
	evs := h.events(t, api.EventBillingPriceChanged)
	require.Len(t, evs, 3)
	require.True(t, strings.HasPrefix(evs[0].Message, "GPU H100 price set to 3.00 per GPU-hour, effective "), evs[0].Message)

	future := time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
	require.Equal(t, http.StatusCreated, h.as(t, "admin", http.MethodPost, "/api/v1/billing/prices",
		`{"kind":"disk","priceMicros":1000000,"effectiveFrom":"`+future+`"}`).StatusCode)
	require.Equal(t, http.StatusBadRequest, h.as(t, "admin", http.MethodPost, "/api/v1/billing/prices",
		`{"kind":"disk","priceMicros":1,"effectiveFrom":"2026-01-01T00:00:00Z"}`).StatusCode)
	require.Equal(t, http.StatusBadRequest, h.as(t, "admin", http.MethodPost, "/api/v1/billing/prices", `{"kind":"gpu","priceMicros":1}`).StatusCode)
	require.Equal(t, http.StatusForbidden, h.as(t, "op", http.MethodPost, "/api/v1/billing/prices", `{"kind":"disk","priceMicros":1}`).StatusCode)

	got := decode[api.BillingPricesResponse](t, h.as(t, "viewer", http.MethodGet, "/api/v1/billing/prices", ""))
	require.Equal(t, "USD", got.Currency)
	require.Len(t, got.Current, 2)
	require.Equal(t, int64(730_000), got.Current[0].PriceMicros, "disk sorts first")
	require.Equal(t, int64(3_000_000), got.Current[1].PriceMicros)
	require.Len(t, got.Upcoming, 1)
	require.Nil(t, got.History, "history is for admins")
	got = decode[api.BillingPricesResponse](t, h.as(t, "admin", http.MethodGet, "/api/v1/billing/prices", ""))
	require.Len(t, got.History, 4)

	// Offers show the H100 price per GPU-hour.
	offers := decode[[]api.GPUOffer](t, h.as(t, "alice", http.MethodGet, "/api/v1/pods/offers", ""))
	require.Len(t, offers, 1)
	require.NotNil(t, offers[0].PricePerHourMicros)
	require.Equal(t, int64(3_000_000), *offers[0].PricePerHourMicros)
}

func TestPodCostMicros(t *testing.T) {
	h := newPodHub(t)
	seedBilling(t, h, userID(t, h, "bob"))
	pod := h.createPod(t, "alice", h.podReq("train", "pytorch"))
	require.Zero(t, pod.CostMicros)
	ctx := context.Background()
	start := time.Now().Add(-30 * time.Minute)
	_, err := h.st.OpenPodInterval(ctx, store.PodInterval{PodID: pod.ID, PodUID: "u1", OwnerID: h.alice.ID, ClusterID: h.cluster.ID,
		GPUs: 2, ScheduledAt: start, Model: "H100", PodName: pod.Name})
	require.NoError(t, err)

	got := decode[api.Pod](t, h.as(t, "alice", http.MethodGet, "/api/v1/pods/"+pod.ID, ""))
	require.InDelta(t, 2_000_000, got.CostMicros, 20_000, "2 GPUs × 30 min × 2.00, open up to now")
	list := decode[[]api.Pod](t, h.as(t, "alice", http.MethodGet, "/api/v1/pods", ""))
	require.Len(t, list, 1)
	require.InDelta(t, 2_000_000, list[0].CostMicros, 20_000)
}

// With no price set, "current" is [] (not null): the portal reads it as a list.
func TestBillingPricesEmptyIsList(t *testing.T) {
	h := newPodHub(t)
	resp := h.as(t, "viewer", http.MethodGet, "/api/v1/billing/prices", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Contains(t, string(body), `"current":[]`)
}
