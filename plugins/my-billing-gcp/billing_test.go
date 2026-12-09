package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	billingv1 "github.com/mycroblog/plugin/gen/my/plugin/billing/v1"
	"github.com/mycroblog/plugin/gen/my/plugin/billing/v1/billingv1connect"
)

var la = mustLocation(pacific)

func mustLocation(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return loc
}

// newService returns a Service of src, at the time now.
func newService(src Source, now time.Time) *Service {
	return &Service{
		Connect:  func(context.Context) (Source, error) { return src, nil },
		Provider: DefaultProvider,
		Location: la,
		Now:      func() time.Time { return now },
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

// fetch calls the Service over Connect, as the server does.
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

func byKey(lines []*billingv1.CostLine) map[string]*billingv1.CostLine {
	m := map[string]*billingv1.CostLine{}
	for _, l := range lines {
		m[l.GetMonth()+" "+l.GetService()+" "+l.GetChargeType().String()] = l
	}
	return m
}

// stubSource answers every fetch with its result and error, and counts its calls.
type stubSource struct {
	res   Result
	err   error
	calls int
}

func (s *stubSource) Fetch(_ context.Context, months []time.Time, today time.Time, maxRequests int) (Result, error) {
	s.calls++
	return s.res, s.err
}

func TestFetchWithoutRequests(t *testing.T) {
	src := &stubSource{}
	res := fetch(t, newService(src, time.Now()), 0, "2026-10", "2026-11")
	if res.GetOutcome() != billingv1.Outcome_OUTCOME_REQUEST_CAP || res.GetRequests() != 0 || len(res.GetLines()) != 0 || src.calls != 0 {
		t.Errorf("got %v, %d requests, %d lines, %d calls; want OUTCOME_REQUEST_CAP and nothing", res.GetOutcome(), res.GetRequests(), len(res.GetLines()), src.calls)
	}
}

func TestFetchWithoutCredentials(t *testing.T) {
	s := newService(nil, time.Now())
	s.Connect = nil
	if res := fetch(t, s, 10, "2026-11"); res.GetOutcome() != billingv1.Outcome_OUTCOME_PERMISSION {
		t.Errorf("not configured: outcome = %v, want OUTCOME_PERMISSION", res.GetOutcome())
	}

	// The client cannot be made, as without Application Default Credentials; the next fetch tries again.
	src := &stubSource{}
	tries := 0
	s.Connect = func(context.Context) (Source, error) {
		if tries++; tries == 1 {
			return nil, errors.New("credentials: could not find default credentials")
		}
		return src, nil
	}
	s.Now = func() time.Time { return time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC) }
	if res := fetch(t, s, 10, "2026-11"); res.GetOutcome() != billingv1.Outcome_OUTCOME_PERMISSION || res.GetRequests() != 0 {
		t.Errorf("no credentials: %v and %d requests, want OUTCOME_PERMISSION and none", res.GetOutcome(), res.GetRequests())
	}
	if res := fetch(t, s, 10, "2026-11"); res.GetOutcome() != billingv1.Outcome_OUTCOME_OK || src.calls != 1 {
		t.Errorf("credentials found: %v after %d calls, want OUTCOME_OK after 1", res.GetOutcome(), src.calls)
	}
}

func TestFetchRejectsBadMonths(t *testing.T) {
	s := newService(&stubSource{}, time.Now())
	mux := http.NewServeMux()
	mux.Handle(NewHandler(s))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := billingv1connect.NewBillingServiceClient(srv.Client(), srv.URL)
	for _, months := range [][]string{nil, {"2026-11", "2026-10"}, {"2026/11"}, {"2026-09", "2026-10", "2026-11"}} {
		_, err := client.Fetch(context.Background(), connect.NewRequest(&billingv1.FetchRequest{Months: months, MaxRequests: 1}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%v: %v, want InvalidArgument", months, err)
		}
	}
}

func TestFetchFutureMonthsCallsNothing(t *testing.T) {
	src := &stubSource{}
	// 2026-11-30 at 23:00 in Los Angeles is December in UTC, and still November for Cloud Billing.
	now := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
	res := fetch(t, newService(src, now), 10, "2026-12")
	if res.GetOutcome() != billingv1.Outcome_OUTCOME_OK || len(res.GetLines()) != 0 || src.calls != 0 {
		t.Errorf("got %v, %d lines, %d calls; want OUTCOME_OK and nothing", res.GetOutcome(), len(res.GetLines()), src.calls)
	}
}

func TestFetchCapsRequests(t *testing.T) {
	var got int
	s := newService(nil, time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC))
	s.Connect = func(context.Context) (Source, error) {
		return sourceFunc(func(maxRequests int) { got = maxRequests }), nil
	}
	s.MaxRequests = 5
	fetch(t, s, 2147483647, "2026-11")
	if got != 5 {
		t.Errorf("the source may make %d requests, want 5 (-max-requests-per-fetch)", got)
	}
	fetch(t, s, 3, "2026-11")
	if got != 3 {
		t.Errorf("the source may make %d requests, want 3 (max_requests)", got)
	}
}

type sourceFunc func(maxRequests int)

func (f sourceFunc) Fetch(_ context.Context, _ []time.Time, _ time.Time, maxRequests int) (Result, error) {
	f(maxRequests)
	return Result{}, nil
}

func TestFetchProviderAndSuffix(t *testing.T) {
	nov := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	src := &stubSource{res: Result{Requests: 1, Lines: []Line{
		{Month: nov, Service: "Cloud Run", Charge: billingv1.ChargeType_CHARGE_TYPE_USAGE, Amount: "1.5", Currency: "USD", Through: nov.AddDate(0, 0, 9)},
	}}}
	s := newService(src, time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC))
	s.Provider, s.ServiceSuffix = "Google Cloud prod", " (prod)"
	res := fetch(t, s, 10, "2026-11")
	l := byKey(res.GetLines())["2026-11 Cloud Run (prod) CHARGE_TYPE_USAGE"]
	if l == nil || l.GetProvider() != "Google Cloud prod" || l.GetCategory() != billingv1.Category_CATEGORY_COMPUTE || l.GetCoveredEnd() != "2026-11-10" || l.GetFinal() {
		t.Errorf("lines = %v, want Cloud Run (prod) under Google Cloud prod, compute, to 2026-11-10", res.GetLines())
	}

	s.ServiceSuffix = strings.Repeat("x", 200)
	if res := fetch(t, s, 10, "2026-11"); res.GetOutcome() != billingv1.Outcome_OUTCOME_INVALID_RESPONSE || res.GetRequests() != 1 {
		t.Errorf("a service of more than 200 characters: %v and %d requests, want OUTCOME_INVALID_RESPONSE and 1", res.GetOutcome(), res.GetRequests())
	}
}

func TestFetchFailureKeepsRequestsAndBytes(t *testing.T) {
	src := &stubSource{res: Result{Requests: 2, BytesBilled: 10 << 20}, err: failure(billingv1.Outcome_OUTCOME_THROTTLED, errors.New("rateLimitExceeded"))}
	res := fetch(t, newService(src, time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)), 10, "2026-11")
	if res.GetOutcome() != billingv1.Outcome_OUTCOME_THROTTLED || res.GetRequests() != 2 || res.GetBytesBilled() != 10<<20 {
		t.Errorf("got %v, %d requests, %d bytes; want OUTCOME_THROTTLED, 2, 10 MiB", res.GetOutcome(), res.GetRequests(), res.GetBytesBilled())
	}
	src.err = errors.New("dial tcp: connection refused")
	if res := fetch(t, newService(src, time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)), 10, "2026-11"); res.GetOutcome() != billingv1.Outcome_OUTCOME_UNAVAILABLE {
		t.Errorf("a network error: %v, want OUTCOME_UNAVAILABLE", res.GetOutcome())
	}
}

func TestClosed(t *testing.T) {
	oct := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	for day, want := range map[int]bool{1: false, 4: false, 5: true, 20: true} {
		if got := closed(oct, time.Date(2026, 11, day, 0, 0, 0, 0, time.UTC)); got != want {
			t.Errorf("October on November %d: final %v, want %v", day, got, want)
		}
	}
}

func TestChargeAndCategory(t *testing.T) {
	for costType, want := range map[string]billingv1.ChargeType{
		"regular": billingv1.ChargeType_CHARGE_TYPE_USAGE, "": billingv1.ChargeType_CHARGE_TYPE_USAGE,
		"tax": billingv1.ChargeType_CHARGE_TYPE_TAX, "adjustment": billingv1.ChargeType_CHARGE_TYPE_ADJUSTMENT,
		"rounding error": billingv1.ChargeType_CHARGE_TYPE_ADJUSTMENT, "something new": billingv1.ChargeType_CHARGE_TYPE_OTHER,
	} {
		if got := chargeOf(costType); got != want {
			t.Errorf("chargeOf(%q) = %v, want %v", costType, got, want)
		}
	}
	if categoryOf("Cloud SQL", billingv1.ChargeType_CHARGE_TYPE_TAX) != billingv1.Category_CATEGORY_OTHER ||
		categoryOf("Cloud SQL", billingv1.ChargeType_CHARGE_TYPE_CREDIT) != billingv1.Category_CATEGORY_DATABASE ||
		categoryOf("Gemini API", billingv1.ChargeType_CHARGE_TYPE_USAGE) != billingv1.Category_CATEGORY_OTHER {
		t.Error("categoryOf does not follow the table")
	}
}

func TestLoadWhere(t *testing.T) {
	if got, err := loadWhere("  sku.description LIKE '%GPU%'  ", ""); err != nil || got != "sku.description LIKE '%GPU%'" {
		t.Errorf("loadWhere = %q, %v", got, err)
	}
	if _, err := loadWhere("TRUE; DROP TABLE x", ""); err == nil {
		t.Error("a ; is accepted")
	}
	if _, err := loadWhere("TRUE", "file"); err == nil {
		t.Error("-where and -where-file together are accepted")
	}
	f := filepath.Join(t.TempDir(), "where.sql")
	if err := os.WriteFile(f, []byte("-- GPUs only\nsku.description LIKE '%GPU%'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := loadWhere("", f); err != nil || got != "-- GPUs only\nsku.description LIKE '%GPU%'" {
		t.Errorf("loadWhere(file) = %q, %v", got, err)
	}
}

func TestChecks(t *testing.T) {
	for _, v := range []string{"my-project.billing_export.gcp_billing_export_v1_012345_6789AB_CDEF01", "example.com:my-project.billing.gcp_billing_export_resource_v1_012345_6789AB_CDEF01"} {
		if _, err := ParseTable(v); err != nil {
			t.Errorf("ParseTable(%q): %v", v, err)
		}
	}
	for _, v := range []string{"", "dataset.table", "my-project.billing.t`able", "My_Project.billing.table", "my-project.bill-ing.table"} {
		if _, err := ParseTable(v); err == nil {
			t.Errorf("ParseTable(%q) accepted", v)
		}
	}
	if err := CheckSubscription("projects/my-project/subscriptions/my-billing-budget"); err != nil {
		t.Error(err)
	}
	for _, v := range []string{"my-billing-budget", "projects/my-project/topics/budget", "projects/my-project/subscriptions/goog-x"} {
		if CheckSubscription(v) == nil {
			t.Errorf("CheckSubscription(%q) accepted", v)
		}
	}
}
