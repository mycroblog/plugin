package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/api/bigquery/v2"
	"google.golang.org/api/option"

	billingv1 "github.com/mycroblog/plugin/gen/my/plugin/billing/v1"
)

var exportTable = Table{"billing-project", "billing_export", "gcp_billing_export_v1_012345_6789AB_CDEF01"}

// fakeBigQuery records the calls to the BigQuery REST API and answers them with answer.
type fakeBigQuery struct {
	mu      sync.Mutex
	calls   []string // method and path
	queries []*bigquery.QueryRequest
	answer  func(w http.ResponseWriter, r *http.Request)
}

func (f *fakeBigQuery) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	if r.Method == http.MethodPost {
		var q bigquery.QueryRequest
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			f.mu.Unlock()
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.queries = append(f.queries, &q)
	}
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	f.answer(w, r)
}

// newBigQuery returns the Source of q on a fake BigQuery that answers with answer.
func newBigQuery(t *testing.T, q Query, answer func(w http.ResponseWriter, r *http.Request)) (*BigQuery, *fakeBigQuery) {
	t.Helper()
	fake := &fakeBigQuery{answer: answer}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	svc, err := bigquery.NewService(context.Background(), option.WithEndpoint(srv.URL+"/bigquery/v2/"), option.WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatal(err)
	}
	q.Table = exportTable
	if q.Credits == "" {
		q.Credits = CreditsSeparate
	}
	return &BigQuery{Jobs: svc.Jobs, QueryProject: "query-project", MaxBytesBilled: DefaultMaxBytesBilled, Query: q, Location: la}, fake
}

// row is a row of the results: invoice month, service, cost type, currency, cost, credits, usage end.
func row(month, service, costType, currency, cost, credits string, usageEnd time.Time) map[string]any {
	end := any(nil)
	if !usageEnd.IsZero() {
		end = fmt.Sprint(usageEnd.UnixMicro())
	}
	return map[string]any{"f": []map[string]any{
		{"v": month}, {"v": service}, {"v": costType}, {"v": currency}, {"v": cost}, {"v": credits}, {"v": end},
	}}
}

func writeJSON(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }

func complete(rows ...map[string]any) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"jobComplete": true, "totalBytesBilled": "10485760", "rows": rows,
			"jobReference": map[string]any{"projectId": "query-project", "jobId": "job-1", "location": "US"},
		})
	}
}

// The rows of October and November 2026: October has usage, credits, an adjustment and a rounding error, and a tax;
// November's credits offset its usage.
var exportRows = []map[string]any{
	// The last usage of October ends at its midnight (PDT): October 31 is its last day.
	row("202610", "Cloud Run", "regular", "USD", "10.5", "-2.25", time.Date(2026, 11, 1, 0, 0, 0, 0, la)),
	row("202610", "Cloud Run", "adjustment", "USD", "-0.5", "0", time.Time{}),
	row("202610", "Cloud Run", "rounding error", "USD", "0.01", "0", time.Time{}),
	row("202610", "Cloud SQL", "tax", "USD", "1.2", "0", time.Time{}),
	row("202611", "Cloud Storage", "regular", "USD", "3.000000001", "-3.000000001", time.Date(2026, 11, 3, 10, 0, 0, 0, la)),
}

type wantLine struct {
	amount   string
	category billingv1.Category
}

func checkLines(t *testing.T, res *billingv1.FetchResponse, want map[string]wantLine) {
	t.Helper()
	got := byKey(res.GetLines())
	if len(got) != len(want) {
		t.Errorf("%d lines, want %d: %v", len(got), len(want), res.GetLines())
	}
	for k, w := range want {
		l := got[k]
		if l == nil {
			t.Errorf("%s: no line", k)
			continue
		}
		if l.GetAmount() != w.amount || l.GetCategory() != w.category || l.GetCurrency() != "USD" || l.GetProvider() != "Google Cloud" {
			t.Errorf("%s: %s %s %v %q, want %s USD %v \"Google Cloud\"", k, l.GetAmount(), l.GetCurrency(), l.GetCategory(), l.GetProvider(), w.amount, w.category)
		}
	}
}

func TestBigQueryFetch(t *testing.T) {
	src, fake := newBigQuery(t, Query{}, complete(exportRows...))
	// November 4, 20:00 in Los Angeles, and already November 5 in UTC: October is not final yet.
	now := time.Date(2026, 11, 5, 4, 0, 0, 0, time.UTC)
	res := fetch(t, newService(src, now), 10, "2026-10", "2026-11")
	if res.GetOutcome() != billingv1.Outcome_OUTCOME_OK || res.GetRequests() != 1 || res.GetBytesBilled() != 10<<20 {
		t.Fatalf("got %v, %d requests, %d bytes; want OUTCOME_OK, 1, 10 MiB", res.GetOutcome(), res.GetRequests(), res.GetBytesBilled())
	}
	checkLines(t, res, map[string]wantLine{
		"2026-10 Cloud Run CHARGE_TYPE_USAGE":      {"10.5", billingv1.Category_CATEGORY_COMPUTE},
		"2026-10 Cloud Run CHARGE_TYPE_CREDIT":     {"-2.25", billingv1.Category_CATEGORY_COMPUTE},
		"2026-10 Cloud Run CHARGE_TYPE_ADJUSTMENT": {"-0.49", billingv1.Category_CATEGORY_COMPUTE},
		"2026-10 Cloud SQL CHARGE_TYPE_TAX":        {"1.2", billingv1.Category_CATEGORY_OTHER},
		"2026-11 Cloud Storage CHARGE_TYPE_USAGE":  {"3.000000001", billingv1.Category_CATEGORY_STORAGE},
		"2026-11 Cloud Storage CHARGE_TYPE_CREDIT": {"-3.000000001", billingv1.Category_CATEGORY_STORAGE},
	})
	for _, l := range res.GetLines() {
		wantEnd := "2026-10-31"
		if l.GetMonth() == "2026-11" {
			wantEnd = "2026-11-03"
		}
		if l.GetFinal() || l.GetCoveredStart() != l.GetMonth()+"-01" || l.GetCoveredEnd() != wantEnd {
			t.Errorf("%s %s: final %v, %s to %s; want an estimate to %s", l.GetMonth(), l.GetService(), l.GetFinal(), l.GetCoveredStart(), l.GetCoveredEnd(), wantEnd)
		}
	}

	if len(fake.queries) != 1 || fake.calls[0] != "POST /bigquery/v2/projects/query-project/queries" {
		t.Fatalf("calls = %v, want one jobs.query in query-project", fake.calls)
	}
	q := fake.queries[0]
	if q.UseLegacySql == nil || *q.UseLegacySql || q.ParameterMode != "NAMED" || q.MaximumBytesBilled != DefaultMaxBytesBilled ||
		!strings.Contains(q.Query, "FROM `billing-project.billing_export.gcp_billing_export_v1_012345_6789AB_CDEF01`") {
		t.Errorf("request = %+v, want standard SQL, named parameters, 1 GiB at most, over the table", q)
	}
	if got := paramValues(q.QueryParameters, "months"); !slices.Equal(got, []string{"202610", "202611"}) {
		t.Errorf("@months = %v, want 202610 and 202611", got)
	}

	// From November 5 in Los Angeles, October is final.
	res = fetch(t, newService(src, time.Date(2026, 11, 5, 8, 0, 0, 0, time.UTC)), 10, "2026-10", "2026-11")
	for _, l := range res.GetLines() {
		if (l.GetMonth() == "2026-10") != l.GetFinal() || l.GetMonth() == "2026-10" && l.GetCoveredEnd() != "2026-10-31" {
			t.Errorf("%s %s: final %v to %s; want October final to its end, November not", l.GetMonth(), l.GetService(), l.GetFinal(), l.GetCoveredEnd())
		}
	}
}

func TestBigQueryCredits(t *testing.T) {
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	t.Run("net", func(t *testing.T) {
		src, _ := newBigQuery(t, Query{Credits: CreditsNet}, complete(exportRows...))
		checkLines(t, fetch(t, newService(src, now), 10, "2026-10", "2026-11"), map[string]wantLine{
			"2026-10 Cloud Run CHARGE_TYPE_USAGE":      {"8.25", billingv1.Category_CATEGORY_COMPUTE},
			"2026-10 Cloud Run CHARGE_TYPE_ADJUSTMENT": {"-0.49", billingv1.Category_CATEGORY_COMPUTE},
			"2026-10 Cloud SQL CHARGE_TYPE_TAX":        {"1.2", billingv1.Category_CATEGORY_OTHER},
			// November's usage nets to 0: no line.
		})
	})
	t.Run("exclude", func(t *testing.T) {
		rows := []map[string]any{row("202611", "Cloud Run", "regular", "USD", "4", "0", time.Time{})}
		src, fake := newBigQuery(t, Query{Credits: CreditsExclude}, complete(rows...))
		checkLines(t, fetch(t, newService(src, now), 10, "2026-11"), map[string]wantLine{
			"2026-11 Cloud Run CHARGE_TYPE_USAGE": {"4", billingv1.Category_CATEGORY_COMPUTE},
		})
		if strings.Contains(fake.queries[0].Query, "credits)") {
			t.Errorf("the query reads the credits: %s", fake.queries[0].Query)
		}
	})
}

func paramValues(params []*bigquery.QueryParameter, name string) []string {
	for _, p := range params {
		if p.Name != name {
			continue
		}
		if p.ParameterType.Type != "ARRAY" {
			return []string{p.ParameterValue.Value}
		}
		var out []string
		for _, v := range p.ParameterValue.ArrayValues {
			out = append(out, v.Value)
		}
		return out
	}
	return nil
}

func TestQuerySQL(t *testing.T) {
	q := Query{
		Table:              exportTable,
		Projects:           []string{"app-prod", "app-db"},
		Labels:             []Label{{"app", "my"}, {"env", "it's prod"}},
		Services:           []string{"Cloud Run", "6F81-5844-456A"},
		ExcludeServices:    []string{"Support"},
		Locations:          []string{"asia-northeast1", "global"},
		Where:              "-- GPUs only\nsku.description LIKE '%GPU%'",
		Credits:            CreditsSeparate,
		ExcludeCreditTypes: []string{"PROMOTION", "FREE_TIER"},
	}
	sql := q.SQL()
	for _, want := range []string{
		"WHERE invoice.month IN UNNEST(@months)\n",
		"  AND project.id IN UNNEST(@projects)\n",
		"  AND EXISTS (SELECT 1 FROM UNNEST(labels) AS l WHERE l.key = @label_key_0 AND l.value = @label_value_0)\n",
		"  AND EXISTS (SELECT 1 FROM UNNEST(labels) AS l WHERE l.key = @label_key_1 AND l.value = @label_value_1)\n",
		"  AND (service.description IN UNNEST(@services) OR service.id IN UNNEST(@services))\n",
		"  AND IFNULL(service.description, '') NOT IN UNNEST(@exclude_services) AND IFNULL(service.id, '') NOT IN UNNEST(@exclude_services)\n",
		"  AND (location.region IN UNNEST(@locations) OR location.location IN UNNEST(@locations))\n",
		"  AND (\n-- GPUs only\nsku.description LIKE '%GPU%'\n  )\nGROUP BY",
		"FROM UNNEST(credits) AS c WHERE IFNULL(c.type, '') NOT IN UNNEST(@exclude_credit_types)",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("the SQL lacks %q:\n%s", want, sql)
		}
	}
	// The values are parameters, never in the SQL.
	for _, v := range []string{"app-prod", "it's prod", "Cloud Run", "Support", "asia-northeast1", "PROMOTION", "202611"} {
		if strings.Contains(sql, v) {
			t.Errorf("the SQL holds the value %q:\n%s", v, sql)
		}
	}
	params := q.Parameters([]time.Time{time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)})
	for name, want := range map[string][]string{
		"months": {"202611"}, "projects": {"app-prod", "app-db"}, "label_key_1": {"env"}, "label_value_1": {"it's prod"},
		"services": {"Cloud Run", "6F81-5844-456A"}, "exclude_services": {"Support"}, "locations": {"asia-northeast1", "global"},
		"exclude_credit_types": {"PROMOTION", "FREE_TIER"},
	} {
		if got := paramValues(params, name); !slices.Equal(got, want) {
			t.Errorf("@%s = %v, want %v", name, got, want)
		}
	}
	// An empty label value is still sent.
	b, _ := json.Marshal(stringParam("label_value_0", ""))
	if !strings.Contains(string(b), `"value":""`) {
		t.Errorf("an empty parameter is %s, without its value", b)
	}

	bare := Query{Table: exportTable, Credits: CreditsSeparate}
	sql = bare.SQL()
	if strings.Contains(sql, "project.id") || strings.Contains(sql, "labels") || strings.Contains(sql, "location") || strings.Contains(sql, "AND") || strings.Contains(sql, "exclude_credit_types") {
		t.Errorf("a query without filters has conditions:\n%s", sql)
	}
	if got := bare.Parameters(nil); len(got) != 1 {
		t.Errorf("a query without filters has %d parameters, want 1 (@months)", len(got))
	}
}

func TestBigQueryWaitsForTheJobAndReadsPages(t *testing.T) {
	ref := map[string]any{"projectId": "query-project", "jobId": "job-1", "location": "asia-northeast1"}
	polls := 0
	answer := func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			writeJSON(w, map[string]any{"jobComplete": false, "jobReference": ref})
		case strings.HasSuffix(r.URL.Path, "/jobs/job-1"):
			if r.URL.Query().Get("location") != "asia-northeast1" {
				http.Error(w, "no location", http.StatusBadRequest)
				return
			}
			writeJSON(w, map[string]any{"statistics": map[string]any{"query": map[string]any{"totalBytesBilled": "20971520"}}})
		case strings.HasSuffix(r.URL.Path, "/queries/job-1") && r.URL.Query().Get("pageToken") == "":
			if polls++; polls == 1 {
				writeJSON(w, map[string]any{"jobComplete": false, "jobReference": ref})
				return
			}
			writeJSON(w, map[string]any{"jobComplete": true, "jobReference": ref, "pageToken": "p2",
				"rows": []map[string]any{row("202611", "Cloud Run", "regular", "USD", "1", "0", time.Time{})}})
		case r.URL.Query().Get("pageToken") == "p2":
			writeJSON(w, map[string]any{"jobComplete": true, "jobReference": ref,
				"rows": []map[string]any{row("202611", "Cloud Run", "regular", "USD", "2", "0", time.Time{})}})
		default:
			http.NotFound(w, r)
		}
	}
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)

	src, fake := newBigQuery(t, Query{}, answer)
	res := fetch(t, newService(src, now), 10, "2026-11")
	// jobs.query, two jobs.getQueryResults until it completes, jobs.get, and the second page.
	if res.GetOutcome() != billingv1.Outcome_OUTCOME_OK || res.GetRequests() != 5 || res.GetBytesBilled() != 20<<20 {
		t.Fatalf("got %v, %d requests, %d bytes; want OUTCOME_OK, 5, 20 MiB: %v", res.GetOutcome(), res.GetRequests(), res.GetBytesBilled(), fake.calls)
	}
	checkLines(t, res, map[string]wantLine{"2026-11 Cloud Run CHARGE_TYPE_USAGE": {"3", billingv1.Category_CATEGORY_COMPUTE}})

	polls = 0
	src, fake = newBigQuery(t, Query{}, answer)
	res = fetch(t, newService(src, now), 4, "2026-11")
	if res.GetOutcome() != billingv1.Outcome_OUTCOME_REQUEST_CAP || res.GetRequests() != 4 || len(res.GetLines()) != 0 || len(fake.calls) != 4 {
		t.Errorf("4 requests allowed: %v, %d requests, %d lines, %d calls; want OUTCOME_REQUEST_CAP, 4, none, 4", res.GetOutcome(), res.GetRequests(), len(res.GetLines()), len(fake.calls))
	}
}

func TestBigQueryJobThatDoesNotComplete(t *testing.T) {
	old := maxPolls
	maxPolls = 2
	t.Cleanup(func() { maxPolls = old })
	ref := map[string]any{"projectId": "query-project", "jobId": "job-1"}
	src, _ := newBigQuery(t, Query{}, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"jobComplete": false, "jobReference": ref})
	})
	res := fetch(t, newService(src, time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)), 10, "2026-11")
	if res.GetOutcome() != billingv1.Outcome_OUTCOME_UNAVAILABLE || res.GetRequests() != 3 {
		t.Errorf("got %v and %d requests, want OUTCOME_UNAVAILABLE and 3", res.GetOutcome(), res.GetRequests())
	}
}

func TestBigQueryErrors(t *testing.T) {
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		status int
		reason string
		want   billingv1.Outcome
	}{
		{400, "bytesBilledLimitExceeded", billingv1.Outcome_OUTCOME_BYTES_CAP},
		{403, "rateLimitExceeded", billingv1.Outcome_OUTCOME_THROTTLED},
		{403, "quotaExceeded", billingv1.Outcome_OUTCOME_THROTTLED},
		{429, "", billingv1.Outcome_OUTCOME_THROTTLED},
		{403, "accessNotConfigured", billingv1.Outcome_OUTCOME_NOT_ENABLED},
		{403, "billingNotEnabled", billingv1.Outcome_OUTCOME_NOT_ENABLED},
		{403, "accessDenied", billingv1.Outcome_OUTCOME_PERMISSION},
		{401, "authError", billingv1.Outcome_OUTCOME_PERMISSION},
		{404, "notFound", billingv1.Outcome_OUTCOME_NOT_FOUND},
		{500, "internalError", billingv1.Outcome_OUTCOME_UNAVAILABLE},
		{503, "backendError", billingv1.Outcome_OUTCOME_UNAVAILABLE},
		{400, "jobBackendError", billingv1.Outcome_OUTCOME_UNAVAILABLE},
		{400, "invalidQuery", billingv1.Outcome_OUTCOME_INVALID_RESPONSE},
	} {
		src, _ := newBigQuery(t, Query{}, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			writeJSON(w, map[string]any{"error": map[string]any{"code": tc.status, "message": "failed", "errors": []map[string]any{{"reason": tc.reason, "message": "failed"}}}})
		})
		if res := fetch(t, newService(src, now), 10, "2026-11"); res.GetOutcome() != tc.want || res.GetRequests() != 1 {
			t.Errorf("HTTP %d %s: %v and %d requests, want %v and 1", tc.status, tc.reason, res.GetOutcome(), res.GetRequests(), tc.want)
		}
	}

	t.Run("unreachable", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		srv.Close()
		svc, err := bigquery.NewService(context.Background(), option.WithEndpoint(srv.URL+"/bigquery/v2/"), option.WithHTTPClient(http.DefaultClient))
		if err != nil {
			t.Fatal(err)
		}
		src := &BigQuery{Jobs: svc.Jobs, QueryProject: "query-project", Query: Query{Table: exportTable, Credits: CreditsSeparate}, Location: la}
		if res := fetch(t, newService(src, now), 10, "2026-11"); res.GetOutcome() != billingv1.Outcome_OUTCOME_UNAVAILABLE || res.GetRequests() != 1 {
			t.Errorf("got %v and %d requests, want OUTCOME_UNAVAILABLE and 1", res.GetOutcome(), res.GetRequests())
		}
	})
	for name, rows := range map[string][]map[string]any{
		"mixed currencies":        {row("202611", "Cloud Run", "regular", "USD", "1", "0", time.Time{}), row("202611", "Cloud SQL", "regular", "JPY", "1", "0", time.Time{})},
		"a month not asked":       {row("202609", "Cloud Run", "regular", "USD", "1", "0", time.Time{})},
		"an amount not a decimal": {row("202611", "Cloud Run", "regular", "USD", "1e3", "0", time.Time{})},
		"no service":              {row("202611", "", "regular", "USD", "1", "0", time.Time{})},
		"a row of 2 columns":      {{"f": []map[string]any{{"v": "202611"}, {"v": "Cloud Run"}}}},
	} {
		src, _ := newBigQuery(t, Query{}, complete(rows...))
		if res := fetch(t, newService(src, now), 10, "2026-11"); res.GetOutcome() != billingv1.Outcome_OUTCOME_INVALID_RESPONSE || len(res.GetLines()) != 0 {
			t.Errorf("%s: %v with %d lines, want OUTCOME_INVALID_RESPONSE and none", name, res.GetOutcome(), len(res.GetLines()))
		}
	}
}
