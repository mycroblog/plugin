package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	billingv1 "github.com/mycroblog/plugin/gen/my/plugin/billing/v1"
	"github.com/mycroblog/plugin/gen/my/plugin/billing/v1/billingv1connect"
)

// fakeDay is a day of a project as fakeNeon answers it.
type fakeDay struct {
	project, plan, date string
	metrics             map[string]any
}

// fakeNeon serves the consumption endpoint: the days, pageSize projects per page.
func fakeNeon(t *testing.T, days []fakeDay, pageSize int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	var projects []string
	byProject := map[string][]fakeDay{}
	for _, d := range days {
		if byProject[d.project] == nil {
			projects = append(projects, d.project)
		}
		byProject[d.project] = append(byProject[d.project], d)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		q := r.URL.Query()
		switch {
		case r.URL.Path != "/consumption_history/v2/projects":
			http.NotFound(w, r)
			return
		case r.Header.Get("Authorization") != "Bearer key":
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"message":"bad key"}`)
			return
		case q.Get("org_id") != "org-1" || q.Get("granularity") != "daily" || q.Get("from") == "" || q.Get("to") == "":
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		start := 0
		if c := q.Get("cursor"); c != "" {
			fmt.Sscan(c, &start)
		}
		type metric struct {
			Name  string `json:"metric_name"`
			Value any    `json:"value"`
		}
		var out struct {
			Projects   []map[string]any  `json:"projects"`
			Pagination map[string]string `json:"pagination"`
		}
		end := min(start+pageSize, len(projects))
		for _, p := range projects[start:end] {
			var cons []map[string]any
			plan := ""
			for _, d := range byProject[p] {
				plan = d.plan
				var ms []metric
				for k, v := range d.metrics {
					ms = append(ms, metric{k, v})
				}
				cons = append(cons, map[string]any{"timeframe_start": d.date + "T00:00:00Z", "timeframe_end": d.date + "T23:59:59Z", "metrics": ms})
			}
			out.Projects = append(out.Projects, map[string]any{
				"project_id": p,
				"periods":    []map[string]any{{"period_id": "p", "period_plan": plan, "period_start": "2026-01-01T00:00:00Z", "consumption": cons}},
			})
		}
		out.Pagination = map[string]string{}
		if end < len(projects) {
			out.Pagination["cursor"] = fmt.Sprint(end)
		}
		json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func newTestService(t *testing.T, url string, now time.Time) *Service {
	t.Helper()
	rates, err := LoadRates("")
	if err != nil {
		t.Fatal(err)
	}
	return &Service{
		Neon:       &Client{BaseURL: url, APIKey: "key", OrgID: "org-1", HTTP: http.DefaultClient},
		Rates:      rates,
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

func byService(lines []*billingv1.CostLine) map[string]*billingv1.CostLine {
	m := map[string]*billingv1.CostLine{}
	for _, l := range lines {
		m[l.GetMonth()+" "+l.GetService()] = l
	}
	return m
}

func TestFetchWithoutRequests(t *testing.T) {
	srv, calls := fakeNeon(t, nil, 100)
	res := fetch(t, newTestService(t, srv.URL, time.Now()), 0, "2026-10", "2026-11")
	if res.GetOutcome() != billingv1.Outcome_OUTCOME_REQUEST_CAP || res.GetRequests() != 0 || len(res.GetLines()) != 0 {
		t.Errorf("got %v, %d requests, %d lines; want OUTCOME_REQUEST_CAP, none, none", res.GetOutcome(), res.GetRequests(), len(res.GetLines()))
	}
	if calls.Load() != 0 {
		t.Errorf("%d calls to Neon, want none", calls.Load())
	}
}

func TestFetchWithoutCredentials(t *testing.T) {
	s := newTestService(t, "http://unused", time.Now())
	s.Neon = nil
	if res := fetch(t, s, 10, "2026-11"); res.GetOutcome() != billingv1.Outcome_OUTCOME_PERMISSION {
		t.Errorf("outcome = %v, want OUTCOME_PERMISSION", res.GetOutcome())
	}
}

func TestFetchPrices(t *testing.T) {
	days := []fakeDay{
		// October, final by Nov 20.
		{"p1", "launch", "2026-10-01", map[string]any{
			metricCompute:        36000, // 10 CU-hours: $1.06
			metricRootStorage:    2e9,   // 2 GB-months: $0.70
			metricChildStorage:   1e9,   // 1 GB-month: $0.35
			metricPublicTransfer: 400e9,
		}},
		{"p1", "launch", "2026-10-31", map[string]any{
			metricPublicTransfer: 150e9,         // 550 GB in the month, 50 billed: $5
			metricObjectTransfer: "10000000000", // as a string; 10 GB more: $1
			metricExtraBranches:  9*24 + 744,    // one extra branch-month: $1.50
		}},
		// September is not asked for.
		{"p1", "launch", "2026-09-30", map[string]any{metricCompute: 3600}},
		// November, an estimate.
		{"p2", "scale", "2026-11-01", map[string]any{
			metricCompute:         3600, // $0.222
			metricPrivateTransfer: 2e9,  // $0.02
			metricFnInvocations:   2e6,  // $1.20
			metricFnActive:        3.6e9,
		}},
		{"p2", "scale", "2026-11-19", map[string]any{metricInstantRestore: 5e9, metricSnapshots: 1e9}},
	}
	srv, _ := fakeNeon(t, days, 100)
	now := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	res := fetch(t, newTestService(t, srv.URL, now), 10, "2026-10", "2026-11")
	if res.GetOutcome() != billingv1.Outcome_OUTCOME_OK || res.GetRequests() != 1 {
		t.Fatalf("got %v and %d requests, want OUTCOME_OK and 1", res.GetOutcome(), res.GetRequests())
	}
	want := map[string]struct {
		amount   string
		category billingv1.Category
	}{
		"2026-10 Neon Compute":                  {"1.06", billingv1.Category_CATEGORY_DATABASE},
		"2026-10 Neon Storage":                  {"1.05", billingv1.Category_CATEGORY_DATABASE},
		"2026-10 Neon Public Network Transfer":  {"6", billingv1.Category_CATEGORY_NETWORK},
		"2026-10 Neon Extra Branches":           {"1.5", billingv1.Category_CATEGORY_DATABASE},
		"2026-11 Neon Compute":                  {"0.222", billingv1.Category_CATEGORY_DATABASE},
		"2026-11 Neon Private Network Transfer": {"0.02", billingv1.Category_CATEGORY_NETWORK},
		"2026-11 Neon Functions":                {"1.32", billingv1.Category_CATEGORY_COMPUTE},
		"2026-11 Neon Instant Restore":          {"1", billingv1.Category_CATEGORY_DATABASE},
		"2026-11 Neon Snapshots":                {"0.09", billingv1.Category_CATEGORY_DATABASE},
	}
	got := byService(res.GetLines())
	if len(got) != len(want) {
		t.Errorf("%d lines, want %d: %v", len(got), len(want), res.GetLines())
	}
	for k, w := range want {
		l := got[k]
		if l == nil {
			t.Errorf("%s: no line", k)
			continue
		}
		if l.GetAmount() != w.amount || l.GetCategory() != w.category || l.GetCurrency() != "USD" || l.GetChargeType() != billingv1.ChargeType_CHARGE_TYPE_USAGE || l.GetProvider() != "Neon" {
			t.Errorf("%s: %s %s %v %v %q, want %s USD %v usage \"Neon\"", k, l.GetAmount(), l.GetCurrency(), l.GetCategory(), l.GetChargeType(), l.GetProvider(), w.amount, w.category)
		}
		if strings.HasPrefix(k, "2026-10") {
			if !l.GetFinal() || l.GetCoveredStart() != "2026-10-01" || l.GetCoveredEnd() != "2026-10-31" {
				t.Errorf("%s: final %v, %s to %s; want final, the whole month", k, l.GetFinal(), l.GetCoveredStart(), l.GetCoveredEnd())
			}
		} else if l.GetFinal() || l.GetCoveredStart() != "2026-11-01" || l.GetCoveredEnd() != "2026-11-19" {
			t.Errorf("%s: final %v, %s to %s; want an estimate to 2026-11-19", k, l.GetFinal(), l.GetCoveredStart(), l.GetCoveredEnd())
		}
	}
}

func TestFetchNotFinalRightAfterTheMonth(t *testing.T) {
	srv, _ := fakeNeon(t, []fakeDay{{"p1", "launch", "2026-10-30", map[string]any{metricCompute: 3600}}}, 100)
	now := time.Date(2026, 11, 2, 23, 0, 0, 0, time.UTC) // 47 hours after October
	l := fetch(t, newTestService(t, srv.URL, now), 10, "2026-10", "2026-11").GetLines()
	if len(l) != 1 || l[0].GetFinal() || l[0].GetCoveredEnd() != "2026-10-30" {
		t.Errorf("lines = %v, want one estimate to 2026-10-30", l)
	}
}

func TestFetchPages(t *testing.T) {
	var days []fakeDay
	for i := range 5 {
		days = append(days, fakeDay{fmt.Sprintf("p%d", i), "launch", "2026-11-10", map[string]any{metricCompute: 3600}})
	}
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)

	t.Run("all", func(t *testing.T) {
		srv, _ := fakeNeon(t, days, 2)
		s := newTestService(t, srv.URL, now)
		pageLimitForTest(t, 2)
		res := fetch(t, s, 10, "2026-11")
		if res.GetRequests() != 3 || len(res.GetLines()) != 1 || res.GetLines()[0].GetAmount() != "0.53" {
			t.Errorf("got %d requests and %v, want 3 and one line of 0.53", res.GetRequests(), res.GetLines())
		}
	})
	t.Run("cap", func(t *testing.T) {
		srv, _ := fakeNeon(t, days, 2)
		s := newTestService(t, srv.URL, now)
		pageLimitForTest(t, 2)
		res := fetch(t, s, 2, "2026-11")
		if res.GetOutcome() != billingv1.Outcome_OUTCOME_REQUEST_CAP || res.GetRequests() != 2 || len(res.GetLines()) != 0 {
			t.Errorf("got %v, %d requests, %d lines; want OUTCOME_REQUEST_CAP, 2, none", res.GetOutcome(), res.GetRequests(), len(res.GetLines()))
		}
	})
}

func pageLimitForTest(t *testing.T, n int) {
	old := pageLimit
	pageLimit = n
	t.Cleanup(func() { pageLimit = old })
}

func TestFetchErrors(t *testing.T) {
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	for status, want := range map[int]billingv1.Outcome{
		http.StatusUnauthorized:        billingv1.Outcome_OUTCOME_PERMISSION,
		http.StatusForbidden:           billingv1.Outcome_OUTCOME_NOT_ENABLED,
		http.StatusNotFound:            billingv1.Outcome_OUTCOME_NOT_FOUND,
		http.StatusTooManyRequests:     billingv1.Outcome_OUTCOME_THROTTLED,
		http.StatusBadRequest:          billingv1.Outcome_OUTCOME_INVALID_RESPONSE,
		http.StatusInternalServerError: billingv1.Outcome_OUTCOME_UNAVAILABLE,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) }))
		res := fetch(t, newTestService(t, srv.URL, now), 10, "2026-11")
		srv.Close()
		if res.GetOutcome() != want || res.GetRequests() != 1 {
			t.Errorf("HTTP %d: %v and %d requests, want %v and 1", status, res.GetOutcome(), res.GetRequests(), want)
		}
	}

	t.Run("unreachable", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		srv.Close()
		if res := fetch(t, newTestService(t, srv.URL, now), 10, "2026-11"); res.GetOutcome() != billingv1.Outcome_OUTCOME_UNAVAILABLE {
			t.Errorf("outcome = %v, want OUTCOME_UNAVAILABLE", res.GetOutcome())
		}
	})
	t.Run("not JSON", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "<html>") }))
		defer srv.Close()
		if res := fetch(t, newTestService(t, srv.URL, now), 10, "2026-11"); res.GetOutcome() != billingv1.Outcome_OUTCOME_INVALID_RESPONSE {
			t.Errorf("outcome = %v, want OUTCOME_INVALID_RESPONSE", res.GetOutcome())
		}
	})
	t.Run("a plan without rates", func(t *testing.T) {
		srv, _ := fakeNeon(t, []fakeDay{{"p1", "enterprise", "2026-11-10", map[string]any{metricCompute: 1}}}, 100)
		if res := fetch(t, newTestService(t, srv.URL, now), 10, "2026-11"); res.GetOutcome() != billingv1.Outcome_OUTCOME_INVALID_RESPONSE || len(res.GetLines()) != 0 {
			t.Errorf("outcome = %v with %d lines, want OUTCOME_INVALID_RESPONSE and none", res.GetOutcome(), len(res.GetLines()))
		}
	})
	t.Run("a month out of Neon's daily window", func(t *testing.T) {
		srv, calls := fakeNeon(t, nil, 100)
		if res := fetch(t, newTestService(t, srv.URL, now), 10, "2026-08"); res.GetOutcome() != billingv1.Outcome_OUTCOME_NOT_FOUND || calls.Load() != 0 {
			t.Errorf("outcome = %v after %d calls, want OUTCOME_NOT_FOUND and none", res.GetOutcome(), calls.Load())
		}
	})
}

func TestFetchFutureMonth(t *testing.T) {
	srv, calls := fakeNeon(t, nil, 100)
	res := fetch(t, newTestService(t, srv.URL, time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)), 10, "2026-12")
	if res.GetOutcome() != billingv1.Outcome_OUTCOME_OK || len(res.GetLines()) != 0 || calls.Load() != 0 {
		t.Errorf("got %v, %d lines, %d calls; want OUTCOME_OK, none, none", res.GetOutcome(), len(res.GetLines()), calls.Load())
	}
}

func TestDecimal(t *testing.T) {
	rates, _ := LoadRates("")
	// One CU-second on Launch: 0.106 / 3600, which has no exact decimal.
	if got := decimal(rates["launch"].computeCUSecond); got != "0.000029444444" {
		t.Errorf("decimal = %s", got)
	}
}
