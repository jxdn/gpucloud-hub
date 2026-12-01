package billing

import (
	"cmp"
	"encoding/csv"
	"io"
	"slices"
	"strconv"
	"time"

	"github.com/jxdn/gpucloud-api/api"
)

// Names resolves IDs for reports. A missing name falls back to the ID.
type Names struct {
	Users    map[string]UserInfo
	Clusters map[string]string // ID → name
}

// UserInfo is what a report shows of a user.
type UserInfo struct {
	Name        string
	BillingCode string
}

func (n Names) user(id string) UserInfo {
	u, ok := n.Users[id]
	if !ok || u.Name == "" {
		u.Name = id
	}
	return u
}

func (n Names) cluster(id string) string {
	if name := n.Clusters[id]; name != "" {
		return name
	}
	return id
}

// Rows groups items into usage rows by q.By, always split by kind. Rows
// are sorted by period, user, cluster, pod, kind and model.
func Rows(items []Item, by []api.BillingGroupBy, names Names) []api.BillingUsageRow {
	has := func(g api.BillingGroupBy) bool { return slices.Contains(by, g) }
	type acc struct {
		row        api.BillingUsageRow
		unitMillis int64
	}
	groups := map[api.BillingUsageRow]*acc{}
	var order []api.BillingUsageRow
	for _, it := range items {
		k := api.BillingUsageRow{Kind: it.Kind}
		switch {
		case has(api.BillingByDay):
			k.Period = it.Day
		case has(api.BillingByMonth):
			k.Period = it.Month
		}
		if has(api.BillingByUser) {
			k.UserID = it.OwnerID
		}
		if has(api.BillingByModel) {
			k.Model = it.Model
		}
		if has(api.BillingByCluster) {
			k.ClusterID = it.ClusterID
		}
		if has(api.BillingByPod) {
			k.PodID = it.PodID
		}
		a := groups[k]
		if a == nil {
			a = &acc{row: k}
			if k.UserID != "" {
				u := names.user(k.UserID)
				a.row.UserName, a.row.BillingCode = u.Name, u.BillingCode
			}
			if k.ClusterID != "" {
				a.row.ClusterName = names.cluster(k.ClusterID)
			}
			groups[k] = a
			order = append(order, k)
		}
		if k.PodID != "" && it.PodName != "" {
			a.row.PodName = it.PodName
		}
		a.unitMillis += it.Units * it.Millis
		a.row.CostMicros += it.CostMicros
		a.row.Unpriced = a.row.Unpriced || !it.Priced
	}
	rows := make([]api.BillingUsageRow, 0, len(order))
	for _, k := range order {
		a := groups[k]
		a.row.Quantity = Quantity(k.Kind, a.unitMillis)
		rows = append(rows, a.row)
	}
	slices.SortStableFunc(rows, func(a, b api.BillingUsageRow) int {
		return cmp.Or(cmp.Compare(a.Period, b.Period), cmp.Compare(a.UserName, b.UserName),
			cmp.Compare(a.ClusterName, b.ClusterName), cmp.Compare(a.PodName, b.PodName),
			cmp.Compare(a.PodID, b.PodID), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Model, b.Model))
	})
	return rows
}

// StatementLines sums items per user into cents: GPU and disk are each
// rounded half up, and the total is their sum. Lines are sorted by name.
func StatementLines(items []Item, names Names) (lines []api.StatementLine, totalCents int64) {
	type acc struct {
		gpu, disk int64
		unpriced  bool
	}
	per := map[string]*acc{}
	for _, it := range items {
		a := per[it.OwnerID]
		if a == nil {
			a = &acc{}
			per[it.OwnerID] = a
		}
		if it.Kind == api.PriceKindDisk {
			a.disk += it.CostMicros
		} else {
			a.gpu += it.CostMicros
		}
		a.unpriced = a.unpriced || !it.Priced
	}
	lines = []api.StatementLine{}
	for id, a := range per {
		u := names.user(id)
		l := api.StatementLine{UserID: id, UserName: u.Name, BillingCode: u.BillingCode,
			GPUCents: api.RoundMicrosToCents(a.gpu), DiskCents: api.RoundMicrosToCents(a.disk), Unpriced: a.unpriced}
		l.TotalCents = l.GPUCents + l.DiskCents
		totalCents += l.TotalCents
		lines = append(lines, l)
	}
	slices.SortFunc(lines, func(a, b api.StatementLine) int {
		return cmp.Or(cmp.Compare(a.UserName, b.UserName), cmp.Compare(a.UserID, b.UserID))
	})
	return lines, totalCents
}

// CSVHeader is the export's header row.
var CSVHeader = []string{"month", "user", "billing_code", "pod_id", "pod_name", "cluster", "kind", "model",
	"units", "start", "end", "quantity", "unit_price", "cost", "currency", "unpriced"}

// WriteCSV writes one row per pod, month, kind and unit price (spec 13
// §10.1). Units are GPUs or GiB; quantity is GPU-hours or GiB-months; unit
// price is per GPU-hour or per GiB-month; times are RFC 3339 UTC.
func WriteCSV(w io.Writer, items []Item, names Names, currency string) error {
	type key struct {
		month, pod, owner, cluster string
		kind                       api.PriceKind
		model                      api.GPUModel
		units, price               int64
		priced                     bool
	}
	type acc struct {
		podName    string
		from, to   time.Time
		unitMillis int64
		cost       int64
	}
	groups := map[key]*acc{}
	var order []key
	for _, it := range items {
		k := key{it.Month, it.PodID, it.OwnerID, it.ClusterID, it.Kind, it.Model, it.Units, it.PriceMicros, it.Priced}
		a := groups[k]
		if a == nil {
			a = &acc{podName: it.PodName, from: it.From, to: it.To}
			groups[k] = a
			order = append(order, k)
		}
		if it.From.Before(a.from) {
			a.from = it.From
		}
		if it.To.After(a.to) {
			a.to = it.To
		}
		a.unitMillis += it.Units * it.Millis
		a.cost += it.CostMicros
	}
	slices.SortStableFunc(order, func(a, b key) int {
		return cmp.Or(cmp.Compare(a.month, b.month), cmp.Compare(names.user(a.owner).Name, names.user(b.owner).Name),
			cmp.Compare(a.pod, b.pod), cmp.Compare(a.kind, b.kind), groups[a].from.Compare(groups[b].from))
	})
	cw := csv.NewWriter(w)
	if err := cw.Write(CSVHeader); err != nil {
		return err
	}
	for _, k := range order {
		a := groups[k]
		u := names.user(k.owner)
		rec := []string{k.month, u.Name, u.BillingCode, k.pod, a.podName, names.cluster(k.cluster), string(k.kind),
			string(k.model), strconv.FormatInt(k.units, 10), a.from.UTC().Format(time.RFC3339),
			a.to.UTC().Format(time.RFC3339), strconv.FormatFloat(Quantity(k.kind, a.unitMillis), 'f', 6, 64),
			api.FormatMicros(k.price), api.FormatMicros(a.cost), currency, strconv.FormatBool(!k.priced)}
		for i, s := range rec {
			rec[i] = csvSafe(s)
		}
		if err := cw.Write(rec); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

// csvSafe defuses spreadsheet formula injection in user-chosen text (pod
// and user names, billing codes).
func csvSafe(s string) string {
	if s != "" && (s[0] == '=' || s[0] == '+' || s[0] == '-' || s[0] == '@' || s[0] == '\t' || s[0] == '\r') {
		return "'" + s
	}
	return s
}
