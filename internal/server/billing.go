package server

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/jxdn/gpucloud-api/api"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/billing"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// Billing API (spec 13 §10.1): prices, usage, the CSV export and monthly
// statements, all computed from the GPU and disk ledgers at request time.
// billingScope decides whose usage a caller sees; handlers only query.

// billingScope limits everyone but admins to their own billing (spec 13
// §10.1): it forces ?user= to the caller and answers 403 when the query
// names another user. Admins see everyone's, or one user's with ?user=.
func (s *Server) billingScope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := auth.PrincipalFrom(r.Context())
		if p == nil {
			writeError(w, http.StatusUnauthorized, api.CodeUnauthenticated, "authentication required")
			return
		}
		if auth.Can(p.Role, auth.ActionAdmin) {
			next.ServeHTTP(w, r)
			return
		}
		q := r.URL.Query()
		for _, id := range q["user"] {
			if id != p.UserID {
				writeError(w, http.StatusForbidden, api.CodeForbidden, "only admins can see other users' billing")
				return
			}
		}
		q.Set("user", p.UserID)
		r2 := r.Clone(r.Context())
		r2.URL.RawQuery = q.Encode()
		next.ServeHTTP(w, r2)
	})
}

// listPrices handles GET /api/v1/billing/prices for everyone: the prices in
// effect and those announced. listPricesAdmin adds the full history.
func (s *Server) listPrices(w http.ResponseWriter, r *http.Request) {
	s.writePrices(w, r, false)
}

func (s *Server) listPricesAdmin(w http.ResponseWriter, r *http.Request) {
	s.writePrices(w, r, true)
}

func (s *Server) writePrices(w http.ResponseWriter, r *http.Request, history bool) {
	prices, err := s.store.ListPrices(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	resp := api.BillingPricesResponse{Currency: s.cfg.BillingCurrency}
	resp.Current, resp.Upcoming = billing.CurrentPrices(prices, time.Now())
	if resp.Current == nil {
		resp.Current = []api.BillingPrice{} // "current" is a required list: [] when no price is set yet
	}
	if history {
		resp.History = prices
	}
	writeJSON(w, http.StatusOK, resp)
}

// setPrice handles POST /api/v1/billing/prices: appends a price effective
// now (effectiveFrom omitted) or later; 201 with the stored row.
func (s *Server) setPrice(w http.ResponseWriter, r *http.Request) {
	var req api.SetPriceRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	now := time.Now()
	if err := req.Validate(now); err != nil {
		writeError(w, http.StatusBadRequest, api.CodeValidation, err.Error())
		return
	}
	p := api.BillingPrice{Kind: req.Kind, Model: req.Model, PriceMicros: req.PriceMicros, EffectiveFrom: now,
		CreatedBy: auth.PrincipalFrom(r.Context()).Actor()}
	if req.EffectiveFrom != nil && req.EffectiveFrom.After(now) {
		p.EffectiveFrom = *req.EffectiveFrom
	}
	p, err := s.store.AddPrice(r.Context(), p, s.clientIP(r))
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

// billingItems reads the ledgers and prices and splits them over [from, to)
// for one user ("" = everyone) and kind ("" = both).
func (s *Server) billingItems(ctx context.Context, userID string, kind api.PriceKind, from, to time.Time, daily bool) ([]billing.Item, error) {
	f := store.LedgerFilter{OwnerID: userID, From: from, To: to}
	var ivs []billing.Interval
	var prices []api.BillingPrice
	err := s.store.InTx(ctx, func(tx *store.Tx) error {
		var err error
		if prices, err = tx.ListPrices(ctx); err != nil {
			return err
		}
		if kind != api.PriceKindDisk {
			gpu, err := tx.ListGPUIntervals(ctx, f)
			if err != nil {
				return err
			}
			ivs = append(ivs, gpuIntervals(gpu)...)
		}
		if kind != api.PriceKindGPU {
			disk, err := tx.ListDiskIntervals(ctx, f)
			if err != nil {
				return err
			}
			ivs = append(ivs, diskIntervals(disk)...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return billing.Split(ivs, prices, billing.Options{Loc: s.cfg.BillingLocation, From: from, To: to, Now: time.Now(), Daily: daily}), nil
}

func gpuIntervals(list []store.PodInterval) []billing.Interval {
	out := make([]billing.Interval, len(list))
	for i, iv := range list {
		out[i] = billing.Interval{Kind: api.PriceKindGPU, PodID: iv.PodID, PodName: iv.PodName, OwnerID: iv.OwnerID,
			ClusterID: iv.ClusterID, Model: iv.Model, Units: int64(iv.GPUs), Start: iv.ScheduledAt, End: iv.EndedAt}
	}
	return out
}

func diskIntervals(list []store.DiskInterval) []billing.Interval {
	out := make([]billing.Interval, len(list))
	for i, iv := range list {
		out[i] = billing.Interval{Kind: api.PriceKindDisk, PodID: iv.PodID, PodName: iv.PodName, OwnerID: iv.OwnerID,
			ClusterID: iv.ClusterID, Units: int64(iv.SizeGiB), Start: iv.StartedAt, End: iv.EndedAt}
	}
	return out
}

// billingNames resolves user and cluster names; deleted ones fall back to
// their IDs.
func (s *Server) billingNames(ctx context.Context) (billing.Names, error) {
	n := billing.Names{Users: map[string]billing.UserInfo{}, Clusters: map[string]string{}}
	users, err := s.store.ListUsers(ctx)
	if err != nil {
		return n, err
	}
	for _, u := range users {
		n.Users[u.ID] = billing.UserInfo{Name: u.Username, BillingCode: u.BillingCode}
	}
	cs, err := s.store.ListClusters(ctx)
	if err != nil {
		return n, err
	}
	for _, c := range cs {
		n.Clusters[c.ID] = c.Name
	}
	return n, nil
}

// billingUsage parses the query and computes the items, answering errors.
func (s *Server) billingUsage(w http.ResponseWriter, r *http.Request, daily bool) (api.BillingUsageQuery, []billing.Item, billing.Names, bool) {
	q, err := api.ParseBillingUsageQuery(r.URL.Query(), time.Now(), s.cfg.BillingLocation)
	if err != nil {
		writeError(w, http.StatusBadRequest, api.CodeValidation, err.Error())
		return q, nil, billing.Names{}, false
	}
	items, err := s.billingItems(r.Context(), q.UserID, q.Kind, q.From, q.To, daily && q.Has(api.BillingByDay))
	if err != nil {
		s.internalError(w, r, err)
		return q, nil, billing.Names{}, false
	}
	names, err := s.billingNames(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return q, nil, billing.Names{}, false
	}
	return q, items, names, true
}

// listBillingUsage handles GET /api/v1/billing/usage.
func (s *Server) listBillingUsage(w http.ResponseWriter, r *http.Request) {
	q, items, names, ok := s.billingUsage(w, r, true)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, api.BillingUsageResponse{
		Currency: s.cfg.BillingCurrency, TimeZone: s.cfg.BillingTimeZone, From: q.From, To: q.To, By: q.By,
		Rows: billing.Rows(items, q.By, names), TotalCostMicros: billing.Total(items),
	})
}

// exportBillingUsage handles GET /api/v1/billing/usage/export.csv: one row
// per pod, month, kind and unit price (by is ignored).
func (s *Server) exportBillingUsage(w http.ResponseWriter, r *http.Request) {
	q, items, names, ok := s.billingUsage(w, r, false)
	if !ok {
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/csv; charset=utf-8")
	h.Set("Content-Disposition", fmt.Sprintf(`attachment; filename="billing-%s-%s.csv"`,
		q.From.In(s.cfg.BillingLocation).Format(api.BillingDayFormat), q.To.In(s.cfg.BillingLocation).Format(api.BillingDayFormat)))
	h.Set("X-Content-Type-Options", "nosniff")
	if err := billing.WriteCSV(w, items, names, s.cfg.BillingCurrency); err != nil {
		s.log.WarnContext(r.Context(), "writing the billing export failed", "request_id", RequestID(r.Context()), "error", err)
	}
}

// getStatement handles GET /api/v1/billing/statements?month=YYYY-MM (this
// month when omitted): per-user totals in cents.
func (s *Server) getStatement(w http.ResponseWriter, r *http.Request) {
	loc, now := s.cfg.BillingLocation, time.Now()
	month := r.URL.Query().Get("month")
	if month == "" {
		month = now.In(loc).Format(api.BillingMonthFormat)
	}
	from, to, err := billing.MonthRange(month, loc)
	if err != nil || from.Format(api.BillingMonthFormat) != month {
		writeError(w, http.StatusBadRequest, api.CodeValidation, fmt.Sprintf("month: %q must be YYYY-MM", truncateUTF8(month, 20)))
		return
	}
	if from.After(now) {
		writeError(w, http.StatusBadRequest, api.CodeValidation, "month: must not be in the future")
		return
	}
	items, err := s.billingItems(r.Context(), r.URL.Query().Get("user"), "", from, to, false)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	names, err := s.billingNames(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	st := api.Statement{Month: month, Currency: s.cfg.BillingCurrency, TimeZone: s.cfg.BillingTimeZone, Final: !now.Before(to)}
	st.Users, st.TotalCents = billing.StatementLines(items, names)
	writeJSON(w, http.StatusOK, st)
}

// podCosts is each pod's cost so far (GPU and disk, all time), for
// Pod.CostMicros. Best effort: on a store error the costs stay 0.
func (s *Server) podCosts(ctx context.Context, list []api.Pod) {
	if len(list) == 0 {
		return
	}
	idx := make(map[string]int, len(list))
	for i := 0; i < len(list); i += 500 {
		chunk := list[i:min(i+500, len(list))]
		ids := make([]string, len(chunk))
		for j, p := range chunk {
			ids[j] = p.ID
			idx[p.ID] = i + j
		}
		var ivs []billing.Interval
		var prices []api.BillingPrice
		err := s.store.InTx(ctx, func(tx *store.Tx) error {
			var err error
			if prices, err = tx.ListPrices(ctx); err != nil {
				return err
			}
			gpu, err := tx.ListGPUIntervals(ctx, store.LedgerFilter{PodIDs: ids})
			if err != nil {
				return err
			}
			disk, err := tx.ListDiskIntervals(ctx, store.LedgerFilter{PodIDs: ids})
			if err != nil {
				return err
			}
			ivs = append(gpuIntervals(gpu), diskIntervals(disk)...)
			return nil
		})
		if err != nil {
			s.log.WarnContext(ctx, "computing pod costs failed", "request_id", RequestID(ctx), "error", err)
			return
		}
		for _, it := range billing.Split(ivs, prices, billing.Options{Loc: s.cfg.BillingLocation, Now: time.Now()}) {
			list[idx[it.PodID]].CostMicros += it.CostMicros
		}
	}
}

// offerPrices fills each offer's price per GPU-hour where one is set.
func (s *Server) offerPrices(ctx context.Context, offers []api.GPUOffer) {
	prices, err := s.store.ListPrices(ctx)
	if err != nil {
		s.log.WarnContext(ctx, "reading prices for offers failed", "request_id", RequestID(ctx), "error", err)
		return
	}
	now := time.Now()
	for i := range offers {
		if p, ok := billing.GPUPriceNow(prices, offers[i].Model, now); ok {
			offers[i].PricePerHourMicros = &p
		}
	}
}
