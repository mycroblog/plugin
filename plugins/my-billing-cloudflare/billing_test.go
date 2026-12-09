package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	billingv1 "github.com/mycroblog/plugin/gen/my/plugin/billing/v1"
	"github.com/mycroblog/plugin/gen/my/plugin/billing/v1/billingv1connect"
)

const account = "023e105f4ecef8ad9ca31a8372d0c353"

// fakeSub is a subscription of fakeAPI's info. Its cycles start on its start, and on the day of the month day, or
// on the last day of a shorter month.
type fakeSub struct {
	id, start, anchor, end string // RFC 3339; end may be empty
	day                    int
}

// fakeRecord is a daily record of fakeAPI.
type fakeRecord struct {
	day      string // YYYY-MM-DD
	days     int    // the length of its charge period in days; 0 means 1
	family   string // ServiceFamilyName
	service  string // ServiceName; empty means "<family> metric"
	cost     string // the JSON of every cost field, verbatim
	costs    map[string]string
	currency string // empty means USD
	sub      string // empty means sub-1
	zoneID   string
	zoneName string
}

// fakeAPI serves billable-usage/info and billable-usage of one account, as the API reference describes them and as a
// real account answers: a range returns the records of its days, `to` excluded, from the first day of a cycle inside
// it on, and none before.
type fakeAPI struct {
	covered bool
	subs    []fakeSub
	records []fakeRecord
	// status, when not 0, is the HTTP status of every answer (usageOnly: of the usage alone), with body, or else an
	// error of code.
	status    int
	code      int
	body      string
	usageOnly bool
	// redirect answers every call with a redirect there.
	redirect string

	mu      sync.Mutex
	queries []string
	calls   int
	headers []http.Header
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.headers = append(f.headers, r.Header.Clone())
	if f.redirect != "" {
		http.Redirect(w, r, f.redirect, http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	usage := r.URL.Path == "/accounts/"+account+"/billable-usage"
	if f.status != 0 && (usage || !f.usageOnly) {
		if f.body != "" {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(f.status)
			fmt.Fprint(w, f.body)
			return
		}
		w.WriteHeader(f.status)
		fmt.Fprintf(w, `{"success":false,"errors":[{"code":%d,"message":"failed"}],"messages":[],"result":null}`, f.code)
		return
	}
	if r.Header.Get("Authorization") != "Bearer billing-read-token" {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"success":false,"errors":[{"code":9106,"message":"Missing X-Auth-Key, X-Auth-Email or Authorization headers"}],"messages":[],"result":null}`)
		return
	}
	switch {
	case r.URL.Path == "/accounts/"+account+"/billable-usage/info":
		var subs []map[string]any
		for _, s := range f.subs {
			m := map[string]any{"id": s.id, "billing_cycle_anchor_timestamp": s.anchor, "start_timestamp": s.start}
			if s.end != "" {
				m["end_timestamp"] = s.end
			}
			subs = append(subs, m)
		}
		b, _ := json.Marshal(map[string]any{"success": true, "errors": []any{}, "messages": []any{}, "result": map[string]any{"covered": f.covered, "subscriptions": subs}})
		w.Write(b)
	case usage:
		from, to := r.URL.Query().Get("from"), r.URL.Query().Get("to")
		f.queries = append(f.queries, from+".."+to)
		if _, err := time.Parse(time.DateOnly, from); err != nil || to <= from {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"success":false,"errors":[{"code":1183,"message":"Invalid request parameters"}],"messages":[],"result":null}`)
			return
		}
		out := []json.RawMessage{}
		for _, rec := range f.records {
			if rec.day >= from && rec.day < to && f.cycleStartsIn(from, rec.day) {
				out = append(out, rec.json())
			}
		}
		b, _ := json.Marshal(map[string]any{"success": true, "errors": []any{}, "messages": []any{}, "result": out})
		w.Write(b)
	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"success":false,"errors":[{"code":7003,"message":"Could not route"}],"messages":[],"result":null}`)
	}
}

// cycleStartsIn reports whether a cycle of a subscription starts in [from, day].
func (f *fakeAPI) cycleStartsIn(from, day string) bool {
	for _, s := range f.subs {
		start, _ := time.Parse(time.RFC3339, s.start)
		anchor, _ := time.Parse(time.RFC3339, s.anchor)
		cday := s.day
		if cday == 0 {
			cday = anchor.Day()
		}
		for d, _ := time.Parse(time.DateOnly, from); d.Format(time.DateOnly) <= day; d = d.AddDate(0, 0, 1) {
			last := time.Date(d.Year(), d.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()
			if d.Format(time.DateOnly) == start.Format(time.DateOnly) || d.Day() == min(cday, last) {
				return true
			}
		}
	}
	return false
}

func (r fakeRecord) json() json.RawMessage {
	start, _ := time.Parse(time.DateOnly, r.day)
	end := start.AddDate(0, 0, max(1, r.days))
	service := r.service
	if service == "" {
		service = r.family + " metric"
	}
	currency := r.currency
	if currency == "" {
		currency = "USD"
	}
	sub := r.sub
	if sub == "" {
		sub = "sub-1"
	}
	m := map[string]any{
		"BillingAccountId": account, "BillingAccountName": "Example", "BillingCurrency": currency,
		"BillingPeriodStart": start.Format(time.RFC3339), "ChargeCategory": "Usage", "ChargeClass": nil,
		"ChargeDescription": service + " usage measured in Count",
		"ChargePeriodStart": start.Format(time.RFC3339), "ChargePeriodEnd": end.Format(time.RFC3339),
		"ConsumedQuantity": 1, "ConsumedUnit": "Count", "CumulatedContractedCost": 0, "CumulatedPricingQuantity": 0,
		"HostProviderName": "Cloudflare", "InvoiceIssuerName": "Cloudflare", "PricingQuantity": 0, "PricingUnit": "Count",
		"ServiceName": service, "ServiceProviderName": "Cloudflare", "ServiceFamilyName": r.family, "SubscriptionId": sub,
		"ZoneId": nil, "ZoneName": nil,
	}
	if r.zoneID != "" {
		m["ZoneId"], m["ZoneName"] = r.zoneID, r.zoneName
	}
	for _, f := range []string{"ContractedCost", "BilledCost", "EffectiveCost", "ListCost"} {
		v := r.cost
		if c, ok := r.costs[f]; ok {
			v = c
		}
		if v != "" {
			m[f] = json.RawMessage(v)
		}
	}
	b, _ := json.Marshal(m)
	return b
}

func newTestService(t *testing.T, f *fakeAPI, now time.Time) *Service {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return newTestServiceAt(t, srv.URL, "ContractedCost", now)
}

func newTestServiceAt(t *testing.T, url, cost string, now time.Time) *Service {
	t.Helper()
	client, err := NewClient(url, "billing-read-token", account, cost, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return &Service{
		Cloudflare: client,
		Provider:   DefaultProvider,
		FinalAfter: 48 * time.Hour,
		Now:        func() time.Time { return now },
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func fetch(t *testing.T, s *Service, maxRequests int32, months ...string) *billingv1.FetchResponse {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(NewHandler(s))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := billingv1connect.NewBillingServiceClient(srv.Client(), srv.URL, connect.WithProtoJSON())
	res, err := client.Fetch(context.Background(), connect.NewRequest(&billingv1.FetchRequest{Months: months, MaxRequests: maxRequests}))
	if err != nil {
		t.Fatal(err)
	}
	return res.Msg
}

// summary is the lines in a comparable form.
func summary(lines []*billingv1.CostLine) []string {
	var out []string
	for _, l := range lines {
		out = append(out, fmt.Sprintf("%s %s %s %s..%s %s %s final=%v %q", l.GetMonth(), l.GetService(), l.GetCategory(),
			l.GetCoveredStart(), l.GetCoveredEnd(), l.GetAmount(), l.GetCurrency(), l.GetFinal(), l.GetProvider()))
	}
	return out
}

// sub9 is a subscription of cycles from the 9th, as on a real account.
var sub9 = []fakeSub{{id: "sub-1", start: "2025-09-09T09:55:13Z", anchor: "2025-10-09T00:00:00Z"}}

func TestFetchWithoutRequests(t *testing.T) {
	f := &fakeAPI{covered: true, subs: sub9}
	res := fetch(t, newTestService(t, f, time.Now()), 0, "2026-10", "2026-11")
	if res.GetOutcome() != billingv1.Outcome_OUTCOME_REQUEST_CAP || res.GetRequests() != 0 || len(res.GetLines()) != 0 {
		t.Errorf("got %v, %d requests, %d lines; want OUTCOME_REQUEST_CAP, none, none", res.GetOutcome(), res.GetRequests(), len(res.GetLines()))
	}
	if f.calls != 0 {
		t.Errorf("%d calls to Cloudflare, want none", f.calls)
	}
}

func TestFetchWithoutCredentials(t *testing.T) {
	s := newTestServiceAt(t, "http://unused.invalid", "ContractedCost", time.Now())
	s.Cloudflare = nil
	if res := fetch(t, s, 10, "2026-11"); res.GetOutcome() != billingv1.Outcome_OUTCOME_PERMISSION || res.GetRequests() != 0 {
		t.Errorf("got %v and %d requests, want OUTCOME_PERMISSION and none", res.GetOutcome(), res.GetRequests())
	}
}

// TestFetchSumsByProduct reads the cycles over October and November: the products are ServiceFamilyName, the amounts
// unrounded, each cycle fetched from its first day to the next cycle's, and October final two days after the cycle
// over its last day ends.
func TestFetchSumsByProduct(t *testing.T) {
	f := &fakeAPI{covered: true, subs: sub9, records: []fakeRecord{
		{day: "2026-09-30", family: "R2", cost: "9.99"}, // a month not asked for
		{day: "2026-10-09", family: "Workers", service: "Workers Standard Requests (first 10M are included)", cost: "0.75"},
		{day: "2026-10-09", family: "Workers", service: "Workers CPU ms (first 30M are included)", cost: "0.000005"},
		{day: "2026-10-31", family: "R2", service: "R2 Data Storage (First 10GB-Month included)", cost: "0.015"},
		{day: "2026-11-08", family: "Workers", cost: "0.25"}, // the last day of a cycle
		{day: "2026-11-11", family: "D1", cost: "0"},         // within the free allowance
		{day: "2026-11-11", family: "Mystery", cost: "1e-3"},
		{day: "2026-11-11", service: "Argo Smart Routing", cost: "0.1"}, // no family: the service is the product
	}}
	now := time.Date(2026, 11, 12, 3, 0, 0, 0, time.UTC)
	res := fetch(t, newTestService(t, f, now), 10, "2026-10", "2026-11")
	if res.GetOutcome() != billingv1.Outcome_OUTCOME_OK || res.GetRequests() != 4 {
		t.Fatalf("got %v and %d requests, want OUTCOME_OK and 4", res.GetOutcome(), res.GetRequests())
	}
	if want := []string{"2026-09-09..2026-10-09", "2026-10-09..2026-11-09", "2026-11-09..2026-11-13"}; !slices.Equal(f.queries, want) {
		t.Errorf("queries %v, want %v", f.queries, want)
	}
	want := []string{
		`2026-10 R2 CATEGORY_STORAGE 2026-10-01..2026-10-31 0.015 USD final=true "Cloudflare"`,
		`2026-10 Workers CATEGORY_COMPUTE 2026-10-01..2026-10-31 0.750005 USD final=true "Cloudflare"`,
		`2026-11 Argo Smart Routing CATEGORY_NETWORK 2026-11-01..2026-11-11 0.1 USD final=false "Cloudflare"`,
		`2026-11 D1 CATEGORY_DATABASE 2026-11-01..2026-11-11 0 USD final=false "Cloudflare"`,
		`2026-11 Mystery CATEGORY_OTHER 2026-11-01..2026-11-11 0.001 USD final=false "Cloudflare"`,
		`2026-11 Workers CATEGORY_COMPUTE 2026-11-01..2026-11-11 0.25 USD final=false "Cloudflare"`,
	}
	if got := summary(res.GetLines()); !slices.Equal(got, want) {
		t.Errorf("lines\n got %q\nwant %q", got, want)
	}
	for _, l := range res.GetLines() {
		if l.GetChargeType() != billingv1.ChargeType_CHARGE_TYPE_USAGE {
			t.Errorf("%s: %v, want usage", l.GetService(), l.GetChargeType())
		}
	}
	for _, h := range f.headers {
		if h.Get("Authorization") != "Bearer billing-read-token" {
			t.Errorf("Authorization = %q, want the token", h.Get("Authorization"))
		}
	}
}

// TestFetchFinal checks the rule of a final month: -final-after after the cycle over its last day ends, or once the
// next month is over for a cycle late in the month.
func TestFetchFinal(t *testing.T) {
	for _, tc := range []struct {
		name, start, anchor, now string
		final                    bool
	}{
		{"before -final-after", "2025-09-09T00:00:00Z", "2025-10-09T00:00:00Z", "2026-11-10T23:00:00Z", false},
		{"after -final-after", "2025-09-09T00:00:00Z", "2025-10-09T00:00:00Z", "2026-11-11T00:00:00Z", true},
		{"a cycle late in the month, during the next month", "2025-01-31T00:00:00Z", "2025-02-28T00:00:00Z", "2026-11-30T12:00:00Z", false},
		{"a cycle late in the month, after the next month", "2025-01-31T00:00:00Z", "2025-02-28T00:00:00Z", "2026-12-01T00:00:00Z", true},
		{"calendar cycles", "2025-01-01T08:00:00Z", "2025-02-01T00:00:00Z", "2026-11-03T00:00:00Z", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeAPI{covered: true, subs: []fakeSub{{id: "sub-1", start: tc.start, anchor: tc.anchor}},
				records: []fakeRecord{{day: "2026-10-20", family: "R2", cost: "1.5"}}}
			if strings.HasPrefix(tc.start, "2025-01-31") {
				f.subs[0].day = 31
			}
			now, _ := time.Parse(time.RFC3339, tc.now)
			l := fetch(t, newTestService(t, f, now), 10, "2026-10").GetLines()
			if len(l) != 1 {
				t.Fatalf("lines = %v", l)
			}
			end := "2026-10-20"
			if tc.final {
				end = "2026-10-31"
			}
			if l[0].GetFinal() != tc.final || l[0].GetCoveredEnd() != end {
				t.Errorf("final %v to %s, want %v to %s", l[0].GetFinal(), l[0].GetCoveredEnd(), tc.final, end)
			}
		})
	}
}

func TestCycles(t *testing.T) {
	day := func(s string) time.Time {
		d, err := time.Parse(time.DateOnly, s)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	for _, tc := range []struct {
		name                       string
		start, anchor, from, until string
		want                       []string
	}{
		{"the 9th", "2025-09-09", "2025-10-09", "2026-10-01", "2026-11-30",
			[]string{"2026-09-09..2026-10-08", "2026-10-09..2026-11-08", "2026-11-09..2026-12-08"}},
		{"the first cycle starts on the subscription's start", "2026-10-29", "2026-11-29", "2026-10-01", "2026-11-30",
			[]string{"2026-10-29..2026-11-28", "2026-11-29..2026-12-28"}},
		{"the 31st in short months", "2025-01-31", "2025-02-28", "2026-02-01", "2026-03-31",
			[]string{"2026-01-31..2026-02-27", "2026-02-28..2026-03-30", "2026-03-31..2026-04-29"}},
		{"the 30th in February of a leap year", "2027-01-30", "2027-02-28", "2028-02-01", "2028-03-31",
			[]string{"2028-01-30..2028-02-28", "2028-02-29..2028-03-29", "2028-03-30..2028-04-29"}},
		{"an anchor on another day than the start", "2026-01-15", "2026-02-01", "2026-01-01", "2026-02-10",
			[]string{"2026-01-15..2026-01-31", "2026-02-01..2026-02-28"}},
		{"calendar months", "2025-01-01", "2025-02-01", "2026-10-01", "2026-11-30",
			[]string{"2026-10-01..2026-10-31", "2026-11-01..2026-11-30"}},
		{"nothing before the start", "2026-12-05", "2027-01-05", "2026-10-01", "2026-11-30", nil},
		{"an empty range", "2025-09-09", "2025-10-09", "2026-11-01", "2026-10-31", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, c := range Cycles(day(tc.start), day(tc.anchor), day(tc.from), day(tc.until)) {
				got = append(got, c.Start.Format(time.DateOnly)+".."+c.End.Format(time.DateOnly))
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("Cycles = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestFetchOverlappingSubscriptions reads two subscriptions whose cycles overlap: a record that both requests answer
// counts once, and records of one metric and day in two zones count apart.
func TestFetchOverlappingSubscriptions(t *testing.T) {
	f := &fakeAPI{covered: true, subs: []fakeSub{
		{id: "sub-1", start: "2025-09-09T00:00:00Z", anchor: "2025-10-09T00:00:00Z"},
		{id: "sub-2", start: "2025-09-20T00:00:00Z", anchor: "2025-10-20T00:00:00Z"},
	}, records: []fakeRecord{
		{day: "2026-11-21", family: "R2", cost: "0.5"},
		{day: "2026-11-21", family: "Argo", cost: "0.25", sub: "sub-2", zoneID: "z1", zoneName: "a.example"},
		{day: "2026-11-21", family: "Argo", cost: "0.5", sub: "sub-2", zoneID: "z2", zoneName: "b.example"},
	}}
	now := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	res := fetch(t, newTestService(t, f, now), 10, "2026-11")
	// The info, and two cycles of each subscription over November.
	if res.GetOutcome() != billingv1.Outcome_OUTCOME_OK || res.GetRequests() != 5 {
		t.Fatalf("got %v and %d requests, want OUTCOME_OK and 5: %v", res.GetOutcome(), res.GetRequests(), f.queries)
	}
	want := []string{
		`2026-11 Argo CATEGORY_NETWORK 2026-11-01..2026-11-21 0.75 USD final=false "Cloudflare"`,
		`2026-11 R2 CATEGORY_STORAGE 2026-11-01..2026-11-21 0.5 USD final=false "Cloudflare"`,
	}
	if got := summary(res.GetLines()); !slices.Equal(got, want) {
		t.Errorf("lines\n got %q\nwant %q", got, want)
	}
}

// TestFetchCancelledSubscription reads the cycles of a cancelled subscription up to its end only.
func TestFetchCancelledSubscription(t *testing.T) {
	f := &fakeAPI{covered: true, subs: []fakeSub{
		{id: "old", start: "2025-01-05T00:00:00Z", anchor: "2025-02-05T00:00:00Z", end: "2026-10-12T00:00:00Z"},
		{id: "sub-1", start: "2026-10-12T00:00:00Z", anchor: "2026-11-12T00:00:00Z"},
	}, records: []fakeRecord{
		{day: "2026-10-06", family: "R2", cost: "1", sub: "old"},
		{day: "2026-10-20", family: "R2", cost: "2"},
		{day: "2026-11-15", family: "R2", cost: "4"},
	}}
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	res := fetch(t, newTestService(t, f, now), 10, "2026-10", "2026-11")
	if want := []string{"2026-09-05..2026-10-05", "2026-10-05..2026-11-05", "2026-10-12..2026-11-12", "2026-11-12..2026-11-21"}; !slices.Equal(f.queries, want) {
		t.Errorf("queries %v, want %v", f.queries, want)
	}
	want := []string{
		`2026-10 R2 CATEGORY_STORAGE 2026-10-01..2026-10-31 3 USD final=true "Cloudflare"`,
		`2026-11 R2 CATEGORY_STORAGE 2026-11-01..2026-11-15 4 USD final=false "Cloudflare"`,
	}
	if got := summary(res.GetLines()); !slices.Equal(got, want) {
		t.Errorf("lines\n got %q\nwant %q", got, want)
	}
}

func TestFetchFilters(t *testing.T) {
	records := []fakeRecord{
		{day: "2026-11-10", family: "R2", service: "R2 Class A Operations", cost: "1"},
		{day: "2026-11-10", family: "R2", service: "R2 Data Storage", cost: "2"},
		{day: "2026-11-10", family: "Workers", service: "Workers Standard Requests", cost: "4"},
		{day: "2026-11-10", family: "Argo", service: "Argo Smart Routing", cost: "8", zoneID: "z1", zoneName: "a.example"},
		{day: "2026-11-10", family: "Argo", service: "Argo Smart Routing", cost: "16", zoneID: "z2", zoneName: "b.example"},
		{day: "2026-11-12", family: "D1", cost: "32"},
	}
	for _, tc := range []struct {
		name   string
		filter Filter
		want   map[string]string
	}{
		{"none", Filter{}, map[string]string{"R2": "3", "Workers": "4", "Argo": "24", "D1": "32"}},
		{"products, in any case", Filter{Products: []string{"r2", "WORKERS"}}, map[string]string{"R2": "3", "Workers": "4"}},
		{"exclude products", Filter{ExcludeProducts: []string{"Argo", "D1"}}, map[string]string{"R2": "3", "Workers": "4"}},
		{"services", Filter{Services: []string{"R2 Data Storage"}}, map[string]string{"R2": "2"}},
		{"exclude services", Filter{ExcludeServices: []string{"R2 Data Storage", "D1 metric"}}, map[string]string{"R2": "1", "Workers": "4", "Argo": "24"}},
		{"a zone by ID", Filter{Zones: []string{"z1"}}, map[string]string{"Argo": "8"}},
		{"zones by ID and name", Filter{Zones: []string{"z1", "B.example"}}, map[string]string{"Argo": "24"}},
		{"all together", Filter{Products: []string{"R2", "Argo"}, ExcludeServices: []string{"R2 Class A Operations"}, Zones: []string{"a.example"}},
			map[string]string{"Argo": "8"}},
		{"nothing left", Filter{Products: []string{"Stream"}}, map[string]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeAPI{covered: true, subs: sub9, records: records}
			s := newTestService(t, f, time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC))
			s.Filter = tc.filter
			res := fetch(t, s, 10, "2026-11")
			if res.GetOutcome() != billingv1.Outcome_OUTCOME_OK {
				t.Fatalf("outcome = %v", res.GetOutcome())
			}
			got := map[string]string{}
			for _, l := range res.GetLines() {
				got[l.GetService()] = l.GetAmount()
				// The days with data are the account's, whatever the filter.
				if l.GetCoveredEnd() != "2026-11-12" {
					t.Errorf("%s: covered to %s, want 2026-11-12", l.GetService(), l.GetCoveredEnd())
				}
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("lines %v, want %v", got, tc.want)
			}
		})
	}
}

// TestFetchCost reads the field of -cost, unrounded: a float64 would not keep 20 digits.
func TestFetchCost(t *testing.T) {
	records := []fakeRecord{{day: "2026-11-10", family: "R2", costs: map[string]string{
		"ContractedCost": "0.12345678901234567891", "BilledCost": "1.5", "EffectiveCost": "2.25", "ListCost": "3",
	}}, {day: "2026-11-11", family: "R2", cost: "0.00000000000000000009"}}
	for field, want := range map[string]string{
		"ContractedCost": "0.123456789012345679", "BilledCost": "1.50000000000000000009",
		"EffectiveCost": "2.25000000000000000009", "ListCost": "3.00000000000000000009",
	} {
		t.Run(field, func(t *testing.T) {
			srv := httptest.NewServer(&fakeAPI{covered: true, subs: sub9, records: records})
			defer srv.Close()
			res := fetch(t, newTestServiceAt(t, srv.URL, field, time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)), 10, "2026-11")
			if l := res.GetLines(); len(l) != 1 || l[0].GetAmount() != want {
				t.Errorf("lines %v, want one of %s", summary(l), want)
			}
		})
	}
	if _, err := NewClient(DefaultAPIURL, "t", account, "CumulatedContractedCost", time.Second); err == nil {
		t.Error("NewClient accepted -cost CumulatedContractedCost")
	}
}

func TestFetchProviderAndSuffix(t *testing.T) {
	f := &fakeAPI{covered: true, subs: sub9, records: []fakeRecord{{day: "2026-11-10", family: "R2", cost: "1"}}}
	s := newTestService(t, f, time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC))
	s.Provider, s.ServiceSuffix = "Cloudflare prod", " (prod)"
	want := []string{`2026-11 R2 (prod) CATEGORY_STORAGE 2026-11-01..2026-11-10 1 USD final=false "Cloudflare prod"`}
	if got := summary(fetch(t, s, 10, "2026-11").GetLines()); !slices.Equal(got, want) {
		t.Errorf("lines %q, want %q", got, want)
	}
}

func TestFetchRequestCap(t *testing.T) {
	f := &fakeAPI{covered: true, subs: sub9, records: []fakeRecord{{day: "2026-11-10", family: "R2", cost: "1"}}}
	// The info and three cycles.
	res := fetch(t, newTestService(t, f, time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)), 3, "2026-10", "2026-11")
	if res.GetOutcome() != billingv1.Outcome_OUTCOME_REQUEST_CAP || res.GetRequests() != 3 || len(res.GetLines()) != 0 || f.calls != 3 {
		t.Errorf("got %v, %d requests, %d lines, %d calls; want OUTCOME_REQUEST_CAP, 3, none, 3", res.GetOutcome(), res.GetRequests(), len(res.GetLines()), f.calls)
	}
}

func TestFetchFutureMonth(t *testing.T) {
	f := &fakeAPI{covered: true, subs: sub9}
	res := fetch(t, newTestService(t, f, time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)), 10, "2026-12")
	if res.GetOutcome() != billingv1.Outcome_OUTCOME_OK || len(res.GetLines()) != 0 || f.calls != 0 {
		t.Errorf("got %v, %d lines, %d calls; want OUTCOME_OK, none, none", res.GetOutcome(), len(res.GetLines()), f.calls)
	}
}

func TestFetchErrors(t *testing.T) {
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		f        *fakeAPI
		want     billingv1.Outcome
		requests int32
	}{
		{"an invalid token (400, 9106)", &fakeAPI{status: 400, code: 9106}, billingv1.Outcome_OUTCOME_PERMISSION, 1},
		{"a token without Billing Read, or another account (403, 10000)", &fakeAPI{status: 403, code: 10000}, billingv1.Outcome_OUTCOME_PERMISSION, 1},
		{"401", &fakeAPI{status: 401, code: 10001}, billingv1.Outcome_OUTCOME_PERMISSION, 1},
		{"not covered", &fakeAPI{covered: false, subs: sub9}, billingv1.Outcome_OUTCOME_NOT_ENABLED, 1},
		{"404", &fakeAPI{status: 404, code: 7003}, billingv1.Outcome_OUTCOME_NOT_FOUND, 1},
		{"429", &fakeAPI{status: 429, code: 971}, billingv1.Outcome_OUTCOME_THROTTLED, 1},
		{"503", &fakeAPI{status: 503, code: 1000}, billingv1.Outcome_OUTCOME_UNAVAILABLE, 1},
		{"502 of a proxy, in HTML", &fakeAPI{status: 502, body: "<html>bad gateway</html>"}, billingv1.Outcome_OUTCOME_UNAVAILABLE, 1},
		{"429 in HTML", &fakeAPI{status: 429, body: "<html>slow down</html>"}, billingv1.Outcome_OUTCOME_THROTTLED, 1},
		{"invalid parameters (400, 1183)", &fakeAPI{status: 400, code: 1183}, billingv1.Outcome_OUTCOME_INVALID_RESPONSE, 1},
		{"the usage fails after the info", &fakeAPI{covered: true, subs: sub9, status: 429, code: 971, usageOnly: true}, billingv1.Outcome_OUTCOME_THROTTLED, 2},
		{"a redirect", &fakeAPI{redirect: "http://elsewhere.invalid/"}, billingv1.Outcome_OUTCOME_INVALID_RESPONSE, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := fetch(t, newTestService(t, tc.f, now), 10, "2026-11")
			if res.GetOutcome() != tc.want || res.GetRequests() != tc.requests || len(res.GetLines()) != 0 {
				t.Errorf("got %v, %d requests, %d lines; want %v, %d, none", res.GetOutcome(), res.GetRequests(), len(res.GetLines()), tc.want, tc.requests)
			}
			// The SDK does not retry, nor follow the redirect.
			if tc.f.calls != int(tc.requests) {
				t.Errorf("%d calls, want %d", tc.f.calls, tc.requests)
			}
		})
	}

	t.Run("unreachable", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		srv.Close()
		if res := fetch(t, newTestServiceAt(t, srv.URL, "ContractedCost", now), 10, "2026-11"); res.GetOutcome() != billingv1.Outcome_OUTCOME_UNAVAILABLE {
			t.Errorf("outcome = %v, want OUTCOME_UNAVAILABLE", res.GetOutcome())
		}
	})
	t.Run("a timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}))
		defer srv.Close()
		s := newTestServiceAt(t, srv.URL, "ContractedCost", now)
		client, _ := NewClient(srv.URL, "billing-read-token", account, "ContractedCost", 50*time.Millisecond)
		s.Cloudflare = client
		if res := fetch(t, s, 10, "2026-11"); res.GetOutcome() != billingv1.Outcome_OUTCOME_UNAVAILABLE {
			t.Errorf("outcome = %v, want OUTCOME_UNAVAILABLE", res.GetOutcome())
		}
	})
	t.Run("not JSON", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"success":true,"result":{"covered":`)
		}))
		defer srv.Close()
		if res := fetch(t, newTestServiceAt(t, srv.URL, "ContractedCost", now), 10, "2026-11"); res.GetOutcome() != billingv1.Outcome_OUTCOME_INVALID_RESPONSE {
			t.Errorf("outcome = %v, want OUTCOME_INVALID_RESPONSE", res.GetOutcome())
		}
	})
}

// TestFetchRefusesWhatItCannotPlace fails on records that cannot be summed into a month.
func TestFetchRefusesWhatItCannotPlace(t *testing.T) {
	now := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	for name, recs := range map[string][]fakeRecord{
		"a record over two days": {{day: "2026-11-10", days: 2, family: "R2", cost: "1"}},
		"two currencies":         {{day: "2026-11-10", family: "R2", cost: "1"}, {day: "2026-11-11", family: "R2", cost: "1", currency: "EUR"}},
		"no product":             {{day: "2026-11-10", service: " ", cost: "1"}},
		"no cost":                {{day: "2026-11-10", family: "R2", costs: map[string]string{"ContractedCost": "null"}}},
		"a cost in a string":     {{day: "2026-11-10", family: "R2", cost: `"1.5"`}},
		"a control character":    {{day: "2026-11-10", family: "R2\x07", cost: "1"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeAPI{covered: true, subs: sub9, records: recs}
			res := fetch(t, newTestService(t, f, now), 10, "2026-11")
			if res.GetOutcome() != billingv1.Outcome_OUTCOME_INVALID_RESPONSE || len(res.GetLines()) != 0 || res.GetRequests() != 3 {
				t.Errorf("got %v, %d lines, %d requests; want OUTCOME_INVALID_RESPONSE, none, 3", res.GetOutcome(), len(res.GetLines()), res.GetRequests())
			}
		})
	}
}

// TestClientReadsNoEnvironment sets the variables of cloudflare.DefaultClientOptions: the client still calls its own
// address, with its own token, and no other header.
func TestClientReadsNoEnvironment(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("the client called CLOUDFLARE_BASE_URL")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer other.Close()
	t.Setenv("CLOUDFLARE_BASE_URL", other.URL)
	t.Setenv("CLOUDFLARE_API_TOKEN", "a-token-that-edits-dns")
	t.Setenv("CLOUDFLARE_API_KEY", "a-global-key")
	t.Setenv("CLOUDFLARE_EMAIL", "someone@example.com")
	t.Setenv("CLOUDFLARE_CUSTOM_HEADERS", "X-Leak: yes")
	f := &fakeAPI{covered: true, subs: sub9, records: []fakeRecord{{day: "2026-11-10", family: "R2", cost: "1"}}}
	if res := fetch(t, newTestService(t, f, time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)), 10, "2026-11"); res.GetOutcome() != billingv1.Outcome_OUTCOME_OK {
		t.Fatalf("outcome = %v", res.GetOutcome())
	}
	for _, h := range f.headers {
		if h.Get("Authorization") != "Bearer billing-read-token" || h.Get("X-Leak") != "" || h.Get("X-Auth-Key") != "" || h.Get("X-Auth-Email") != "" {
			t.Errorf("headers %v, want the token alone", h)
		}
	}
}

func TestNewClientChecksItsOptions(t *testing.T) {
	for name, id := range map[string]string{"empty": "", "uppercase": strings.ToUpper(account), "short": account[:31]} {
		if _, err := NewClient(DefaultAPIURL, "t", id, "ContractedCost", time.Second); err == nil {
			t.Errorf("%s account ID: NewClient = nil error", name)
		}
	}
}

func TestDecimal(t *testing.T) {
	for in, want := range map[string]string{"0": "0", "3": "3", "-1.75": "-1.75", "1e-3": "0.001", "0.10": "0.1", "123456789.000000000000000001": "123456789.000000000000000001"} {
		r, _ := new(big.Rat).SetString(in)
		if got := decimal(r); got != want {
			t.Errorf("decimal(%s) = %s, want %s", in, got, want)
		}
	}
}
