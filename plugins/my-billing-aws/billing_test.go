package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/costexplorer"
	cetypes "github.com/aws/aws-sdk-go-v2/service/costexplorer/types"
	"github.com/aws/smithy-go"

	billingv1 "github.com/mycroblog/plugin/gen/my/plugin/billing/v1"
	"github.com/mycroblog/plugin/gen/my/plugin/billing/v1/billingv1connect"
)

// now is the time of the tests: October 2026 has data through the 20th.
var now = time.Date(2026, time.October, 21, 9, 30, 0, 0, time.UTC)

// group is a group of a fake answer: service, record type, amount.
type group struct{ service, recordType, amount string }

// fakeCE answers GetCostAndUsage with the months of results, each split over pages, or with err.
type fakeCE struct {
	mu       sync.Mutex
	results  []cetypes.ResultByTime
	pages    int
	err      error
	requests []*costexplorer.GetCostAndUsageInput
}

func result(month string, estimated bool, metric string, groups ...group) cetypes.ResultByTime {
	start, _ := time.Parse("2006-01", month)
	r := cetypes.ResultByTime{
		TimePeriod: &cetypes.DateInterval{Start: aws.String(start.Format(time.DateOnly)), End: aws.String(start.AddDate(0, 1, 0).Format(time.DateOnly))},
		Estimated:  estimated,
	}
	for _, g := range groups {
		r.Groups = append(r.Groups, cetypes.Group{
			Keys:    []string{g.service, g.recordType},
			Metrics: map[string]cetypes.MetricValue{metric: {Amount: aws.String(g.amount), Unit: aws.String("USD")}},
		})
	}
	return r
}

func (f *fakeCE) GetCostAndUsage(ctx context.Context, in *costexplorer.GetCostAndUsageInput, _ ...func(*costexplorer.Options)) (*costexplorer.GetCostAndUsageOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := *in
	f.requests = append(f.requests, &cp)
	if f.err != nil {
		return nil, f.err
	}
	pages := max(1, f.pages)
	page := 0
	if t := aws.ToString(in.NextPageToken); t != "" {
		page, _ = strconv.Atoi(t)
	}
	out := &costexplorer.GetCostAndUsageOutput{}
	// Page n has the n-th group of each result, and the rest goes to the last page.
	for _, r := range f.results {
		pr := r
		pr.Groups = nil
		for i, g := range r.Groups {
			if i%pages == page {
				pr.Groups = append(pr.Groups, g)
			}
		}
		out.ResultsByTime = append(out.ResultsByTime, pr)
	}
	if page+1 < pages {
		out.NextPageToken = aws.String(strconv.Itoa(page + 1))
	}
	return out, nil
}

func (f *fakeCE) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func newTestService(t *testing.T, ce CostExplorer) *Service {
	t.Helper()
	caps, err := LoadCaps(4, 120, "")
	if err != nil {
		t.Fatal(err)
	}
	return &Service{
		CE:       ce,
		Caps:     caps,
		Metric:   DefaultMetric,
		Provider: DefaultProvider,
		Now:      func() time.Time { return now },
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func fetch(t *testing.T, s *Service, maxRequests int32, months ...string) *billingv1.FetchResponse {
	t.Helper()
	mux := httptestMux(s)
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

func TestFetchWithoutRequests(t *testing.T) {
	ce := &fakeCE{}
	res := fetch(t, newTestService(t, ce), 0, "2026-09", "2026-10")
	if res.GetOutcome() != billingv1.Outcome_OUTCOME_REQUEST_CAP || res.GetRequests() != 0 || ce.calls() != 0 {
		t.Errorf("got %v, %d requests, %d calls; want OUTCOME_REQUEST_CAP, none, none", res.GetOutcome(), res.GetRequests(), ce.calls())
	}
}

func TestFetchWithoutConfiguration(t *testing.T) {
	s := newTestService(t, nil)
	if res := fetch(t, s, 10, "2026-10"); res.GetOutcome() != billingv1.Outcome_OUTCOME_PERMISSION || res.GetRequests() != 0 {
		t.Errorf("got %v and %d requests, want OUTCOME_PERMISSION and none", res.GetOutcome(), res.GetRequests())
	}
}

func TestFetchLines(t *testing.T) {
	m := DefaultMetric
	ce := &fakeCE{results: []cetypes.ResultByTime{
		result("2026-09", false, m,
			group{"Amazon Simple Storage Service", "Usage", "1.25"},
			group{"Amazon Simple Storage Service", "DiscountedUsage", "0.105"},
			group{"Amazon Simple Storage Service", "Credit", "-0.5"},
			group{"Amazon Simple Storage Service", "Tax", "0.1"},
			group{"Amazon Route 53", "Usage", "0.5"},
			group{"Some New Service", "SavingsPlanNegation", "-1"},
		),
		result("2026-10", true, m,
			group{"AWS Lambda", "Usage", "0.000001"},
			group{"Tax", "Tax", "0.3"},
		),
	}}
	s := newTestService(t, ce)
	res := fetch(t, s, 10, "2026-09", "2026-10")
	if res.GetOutcome() != billingv1.Outcome_OUTCOME_OK || res.GetRequests() != 1 {
		t.Fatalf("got %v and %d requests, want OUTCOME_OK and 1", res.GetOutcome(), res.GetRequests())
	}
	type want struct {
		amount   string
		category billingv1.Category
	}
	wants := map[string]want{
		"2026-09 Amazon Simple Storage Service CHARGE_TYPE_USAGE":  {"1.355", billingv1.Category_CATEGORY_STORAGE},
		"2026-09 Amazon Simple Storage Service CHARGE_TYPE_CREDIT": {"-0.5", billingv1.Category_CATEGORY_STORAGE},
		"2026-09 Amazon Simple Storage Service CHARGE_TYPE_TAX":    {"0.1", billingv1.Category_CATEGORY_OTHER},
		"2026-09 Amazon Route 53 CHARGE_TYPE_USAGE":                {"0.5", billingv1.Category_CATEGORY_DOMAIN},
		"2026-09 Some New Service CHARGE_TYPE_OTHER":               {"-1", billingv1.Category_CATEGORY_OTHER},
		"2026-10 AWS Lambda CHARGE_TYPE_USAGE":                     {"0.000001", billingv1.Category_CATEGORY_COMPUTE},
		"2026-10 Tax CHARGE_TYPE_TAX":                              {"0.3", billingv1.Category_CATEGORY_OTHER},
	}
	got := byKey(res.GetLines())
	if len(got) != len(wants) {
		t.Errorf("%d lines, want %d: %v", len(got), len(wants), res.GetLines())
	}
	for k, w := range wants {
		l := got[k]
		if l == nil {
			t.Errorf("%s: no line", k)
			continue
		}
		if l.GetAmount() != w.amount || l.GetCategory() != w.category || l.GetCurrency() != "USD" || l.GetProvider() != "AWS" {
			t.Errorf("%s: %s %s %v %q, want %s USD %v \"AWS\"", k, l.GetAmount(), l.GetCurrency(), l.GetCategory(), l.GetProvider(), w.amount, w.category)
		}
		if l.GetMonth() == "2026-09" {
			if !l.GetFinal() || l.GetCoveredStart() != "2026-09-01" || l.GetCoveredEnd() != "2026-09-30" {
				t.Errorf("%s: final %v, %s to %s; want final, the whole month", k, l.GetFinal(), l.GetCoveredStart(), l.GetCoveredEnd())
			}
		} else if l.GetFinal() || l.GetCoveredStart() != "2026-10-01" || l.GetCoveredEnd() != "2026-10-20" {
			t.Errorf("%s: final %v, %s to %s; want an estimate to 2026-10-20", k, l.GetFinal(), l.GetCoveredStart(), l.GetCoveredEnd())
		}
	}

	in := ce.requests[0]
	if aws.ToString(in.TimePeriod.Start) != "2026-09-01" || aws.ToString(in.TimePeriod.End) != "2026-10-22" {
		t.Errorf("time period %s to %s, want 2026-09-01 to 2026-10-22 (tomorrow, exclusive)", aws.ToString(in.TimePeriod.Start), aws.ToString(in.TimePeriod.End))
	}
	if in.Granularity != cetypes.GranularityMonthly || len(in.Metrics) != 1 || in.Metrics[0] != m || len(in.GroupBy) != 2 ||
		aws.ToString(in.GroupBy[0].Key) != "SERVICE" || aws.ToString(in.GroupBy[1].Key) != "RECORD_TYPE" || in.Filter != nil || in.BillingViewArn != nil {
		t.Errorf("request %+v", in)
	}
}

func TestFetchOnTheFirstOfAMonth(t *testing.T) {
	ce := &fakeCE{results: []cetypes.ResultByTime{result("2026-10", true, DefaultMetric, group{"AWS Lambda", "Usage", "1"})}}
	s := newTestService(t, ce)
	s.Now = func() time.Time { return time.Date(2026, 10, 1, 3, 0, 0, 0, time.UTC) }
	l := fetch(t, s, 10, "2026-10").GetLines()
	if len(l) != 1 || l[0].GetCoveredEnd() != "2026-10-01" {
		t.Errorf("lines = %v, want one covering 2026-10-01 alone", l)
	}
}

func TestFetchFutureMonth(t *testing.T) {
	ce := &fakeCE{}
	res := fetch(t, newTestService(t, ce), 10, "2026-11")
	if res.GetOutcome() != billingv1.Outcome_OUTCOME_OK || len(res.GetLines()) != 0 || ce.calls() != 0 {
		t.Errorf("got %v, %d lines, %d calls; want OUTCOME_OK, none, none", res.GetOutcome(), len(res.GetLines()), ce.calls())
	}
}

func TestFetchProviderAndSuffix(t *testing.T) {
	ce := &fakeCE{results: []cetypes.ResultByTime{result("2026-10", true, DefaultMetric, group{"Amazon Simple Storage Service", "Usage", "2"})}}
	s := newTestService(t, ce)
	s.Provider, s.ServiceSuffix = "AWS prod", " (prod)"
	l := fetch(t, s, 10, "2026-10").GetLines()
	if len(l) != 1 || l[0].GetProvider() != "AWS prod" || l[0].GetService() != "Amazon Simple Storage Service (prod)" || l[0].GetCategory() != billingv1.Category_CATEGORY_STORAGE {
		t.Errorf("lines = %v, want one of \"AWS prod\", Amazon Simple Storage Service (prod), storage", l)
	}
}

func TestFetchExclusions(t *testing.T) {
	ce := &fakeCE{results: []cetypes.ResultByTime{result("2026-10", true, DefaultMetric,
		group{"Amazon Simple Storage Service", "Usage", "2"},
		group{"Amazon Simple Storage Service", "Credit", "-2"},
		group{"Tax", "Tax", "0.2"},
		group{"AWS Support (Business)", "Support", "100"},
		group{"AWS Lambda", "Usage", "1"},
	)}}
	s := newTestService(t, ce)
	s.Exclude = Exclusions{Services: []string{"AWS Support (Business)"}, RecordTypes: []string{"credit", "Tax"}}
	got := byKey(fetch(t, s, 10, "2026-10").GetLines())
	if len(got) != 2 || got["2026-10 Amazon Simple Storage Service CHARGE_TYPE_USAGE"] == nil || got["2026-10 AWS Lambda CHARGE_TYPE_USAGE"] == nil {
		t.Errorf("lines = %v, want the usage of S3 and Lambda alone", got)
	}
}

func TestFetchFilterAndBillingView(t *testing.T) {
	ce := &fakeCE{}
	s := newTestService(t, ce)
	f, err := Filters{LinkedAccounts: []string{"123456789012"}, Tags: []string{"app=my"}}.Build()
	if err != nil {
		t.Fatal(err)
	}
	s.Filter, s.BillingView, s.Metric = f, "arn:aws:billing::123456789012:billingview/custom-1a2b3c4d", "AmortizedCost"
	if res := fetch(t, s, 10, "2026-10"); res.GetOutcome() != billingv1.Outcome_OUTCOME_OK {
		t.Fatalf("outcome = %v", res.GetOutcome())
	}
	in := ce.requests[0]
	if in.Filter != f || aws.ToString(in.BillingViewArn) != s.BillingView || in.Metrics[0] != "AmortizedCost" {
		t.Errorf("request filter %v, view %q, metrics %v", in.Filter, aws.ToString(in.BillingViewArn), in.Metrics)
	}
}

func TestFetchAnalyticsMetricBeforeNovember2026(t *testing.T) {
	ce := &fakeCE{}
	s := newTestService(t, ce)
	s.Metric = "BilledCost"
	if res := fetch(t, s, 10, "2026-10"); res.GetOutcome() != billingv1.Outcome_OUTCOME_NOT_FOUND || ce.calls() != 0 {
		t.Errorf("got %v after %d calls, want OUTCOME_NOT_FOUND and none", res.GetOutcome(), ce.calls())
	}
	s.Now = func() time.Time { return time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC) }
	if res := fetch(t, s, 10, "2026-11", "2026-12"); res.GetOutcome() != billingv1.Outcome_OUTCOME_OK || ce.calls() != 1 {
		t.Errorf("got %v after %d calls, want OUTCOME_OK and 1", res.GetOutcome(), ce.calls())
	}
}

func TestFetchPages(t *testing.T) {
	groups := []group{
		{"AWS Lambda", "Usage", "1.5"}, {"AWS Lambda", "Usage", "0.25"}, {"AWS Lambda", "DiscountedUsage", "0.125"},
	}
	t.Run("all", func(t *testing.T) {
		ce := &fakeCE{pages: 3, results: []cetypes.ResultByTime{result("2026-10", true, DefaultMetric, groups...)}}
		res := fetch(t, newTestService(t, ce), 10, "2026-10")
		if res.GetRequests() != 3 || len(res.GetLines()) != 1 || res.GetLines()[0].GetAmount() != "1.875" {
			t.Errorf("got %d requests and %v, want 3 and one line of 1.875", res.GetRequests(), res.GetLines())
		}
		if aws.ToString(ce.requests[2].NextPageToken) != "2" {
			t.Errorf("third request's token %q, want 2", aws.ToString(ce.requests[2].NextPageToken))
		}
	})
	t.Run("max_requests", func(t *testing.T) {
		ce := &fakeCE{pages: 3, results: []cetypes.ResultByTime{result("2026-10", true, DefaultMetric, groups...)}}
		res := fetch(t, newTestService(t, ce), 2, "2026-10")
		if res.GetOutcome() != billingv1.Outcome_OUTCOME_REQUEST_CAP || res.GetRequests() != 2 || len(res.GetLines()) != 0 || ce.calls() != 2 {
			t.Errorf("got %v, %d requests, %d lines, %d calls; want OUTCOME_REQUEST_CAP, 2, none, 2", res.GetOutcome(), res.GetRequests(), len(res.GetLines()), ce.calls())
		}
	})
	t.Run("daily cap", func(t *testing.T) {
		ce := &fakeCE{pages: 3, results: []cetypes.ResultByTime{result("2026-10", true, DefaultMetric, groups...)}}
		s := newTestService(t, ce)
		s.Caps.PerDay = 2
		res := fetch(t, s, 2147483647, "2026-10")
		if res.GetOutcome() != billingv1.Outcome_OUTCOME_REQUEST_CAP || res.GetRequests() != 2 || ce.calls() != 2 {
			t.Errorf("got %v, %d requests, %d calls; want OUTCOME_REQUEST_CAP, 2, 2", res.GetOutcome(), res.GetRequests(), ce.calls())
		}
	})
}

func TestFetchCapsAcrossARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	ce := &fakeCE{results: []cetypes.ResultByTime{result("2026-10", true, DefaultMetric, group{"AWS Lambda", "Usage", "1"})}}
	start := func() *Service {
		s := newTestService(t, ce)
		caps, err := LoadCaps(2, 3, path)
		if err != nil {
			t.Fatal(err)
		}
		s.Caps = caps
		return s
	}
	s := start()
	for range 2 {
		if res := fetch(t, s, 2147483647, "2026-10"); res.GetOutcome() != billingv1.Outcome_OUTCOME_OK {
			t.Fatalf("outcome = %v", res.GetOutcome())
		}
	}
	// A restart keeps the day's count: the daily cap of 2 is reached.
	s = start()
	if res := fetch(t, s, 2147483647, "2026-10"); res.GetOutcome() != billingv1.Outcome_OUTCOME_REQUEST_CAP || res.GetRequests() != 0 {
		t.Errorf("got %v and %d requests, want OUTCOME_REQUEST_CAP and none", res.GetOutcome(), res.GetRequests())
	}
	// The next day has 2 again, but the month only 1 left.
	s.Now = func() time.Time { return now.Add(24 * time.Hour) }
	if res := fetch(t, s, 2147483647, "2026-10"); res.GetOutcome() != billingv1.Outcome_OUTCOME_OK {
		t.Errorf("outcome = %v, want OUTCOME_OK", res.GetOutcome())
	}
	s = start()
	s.Now = func() time.Time { return now.Add(24 * time.Hour) }
	if res := fetch(t, s, 2147483647, "2026-10"); res.GetOutcome() != billingv1.Outcome_OUTCOME_REQUEST_CAP {
		t.Errorf("outcome = %v, want OUTCOME_REQUEST_CAP from the monthly cap", res.GetOutcome())
	}
	if ce.calls() != 3 {
		t.Errorf("%d calls, want 3", ce.calls())
	}
}

// fakeCredentials fail with err.
type fakeCredentials struct{ err error }

func (f fakeCredentials) Retrieve(context.Context) (aws.Credentials, error) {
	return aws.Credentials{AccessKeyID: "AKID", SecretAccessKey: "secret"}, f.err
}

func TestFetchCredentials(t *testing.T) {
	for name, c := range map[string]struct {
		err  error
		want billingv1.Outcome
	}{
		"none found":       {errors.New("failed to refresh cached credentials, no EC2 IMDS role found"), billingv1.Outcome_OUTCOME_PERMISSION},
		"role refused":     {&smithy.OperationError{ServiceID: "STS", OperationName: "AssumeRole", Err: &smithy.GenericAPIError{Code: "AccessDenied"}}, billingv1.Outcome_OUTCOME_PERMISSION},
		"STS throttles":    {&smithy.OperationError{ServiceID: "STS", OperationName: "AssumeRole", Err: &smithy.GenericAPIError{Code: "Throttling"}}, billingv1.Outcome_OUTCOME_THROTTLED},
		"bad Google token": {&smithy.OperationError{ServiceID: "STS", OperationName: "AssumeRoleWithWebIdentity", Err: &smithy.GenericAPIError{Code: "InvalidIdentityToken"}}, billingv1.Outcome_OUTCOME_PERMISSION},
	} {
		t.Run(name, func(t *testing.T) {
			ce := &fakeCE{}
			s := newTestService(t, ce)
			s.Credentials = fakeCredentials{c.err}
			res := fetch(t, s, 10, "2026-10")
			if res.GetOutcome() != c.want || res.GetRequests() != 0 || ce.calls() != 0 {
				t.Errorf("got %v, %d requests, %d calls; want %v, none, none", res.GetOutcome(), res.GetRequests(), ce.calls(), c.want)
			}
		})
	}
}

func TestFetchErrors(t *testing.T) {
	for name, c := range map[string]struct {
		err  error
		want billingv1.Outcome
	}{
		"not enabled":        {&cetypes.DataUnavailableException{}, billingv1.Outcome_OUTCOME_NOT_ENABLED},
		"limit":              {&cetypes.LimitExceededException{}, billingv1.Outcome_OUTCOME_THROTTLED},
		"bill expired":       {&cetypes.BillExpirationException{}, billingv1.Outcome_OUTCOME_NOT_FOUND},
		"no such view":       {&cetypes.ResourceNotFoundException{}, billingv1.Outcome_OUTCOME_NOT_FOUND},
		"view not healthy":   {&cetypes.BillingViewHealthStatusException{}, billingv1.Outcome_OUTCOME_NOT_ENABLED},
		"bad token":          {&cetypes.InvalidNextTokenException{}, billingv1.Outcome_OUTCOME_INVALID_RESPONSE},
		"access denied":      {&smithy.GenericAPIError{Code: "AccessDeniedException"}, billingv1.Outcome_OUTCOME_PERMISSION},
		"opt in":             {&smithy.GenericAPIError{Code: "OptInRequired"}, billingv1.Outcome_OUTCOME_NOT_ENABLED},
		"throttling":         {&smithy.GenericAPIError{Code: "ThrottlingException"}, billingv1.Outcome_OUTCOME_THROTTLED},
		"validation":         {&smithy.GenericAPIError{Code: "ValidationException"}, billingv1.Outcome_OUTCOME_INVALID_RESPONSE},
		"server fault":       {&smithy.GenericAPIError{Code: "InternalFailure", Fault: smithy.FaultServer}, billingv1.Outcome_OUTCOME_UNAVAILABLE},
		"network":            {errors.New("dial tcp: connection refused"), billingv1.Outcome_OUTCOME_UNAVAILABLE},
		"deserialization":    {&smithy.DeserializationError{Err: errors.New("bad JSON")}, billingv1.Outcome_OUTCOME_INVALID_RESPONSE},
		"unknown fault code": {&smithy.GenericAPIError{Code: "SomethingNew", Fault: smithy.FaultUnknown}, billingv1.Outcome_OUTCOME_INVALID_RESPONSE},
	} {
		t.Run(name, func(t *testing.T) {
			ce := &fakeCE{err: c.err}
			res := fetch(t, newTestService(t, ce), 10, "2026-10")
			if res.GetOutcome() != c.want || res.GetRequests() != 1 {
				t.Errorf("got %v and %d requests, want %v and 1", res.GetOutcome(), res.GetRequests(), c.want)
			}
		})
	}
}

func TestFetchInvalidAnswers(t *testing.T) {
	m := DefaultMetric
	bad := map[string]cetypes.ResultByTime{
		"no time period":  {Groups: []cetypes.Group{}},
		"mid-month start": {TimePeriod: &cetypes.DateInterval{Start: aws.String("2026-10-05"), End: aws.String("2026-11-01")}},
		"one key":         {TimePeriod: &cetypes.DateInterval{Start: aws.String("2026-10-01")}, Groups: []cetypes.Group{{Keys: []string{"AWS Lambda"}}}},
		"exponent":        result("2026-10", true, m, group{"AWS Lambda", "Usage", "1e3"}),
		"other metric":    result("2026-10", true, "UnblendedCost", group{"AWS Lambda", "Usage", "1"}),
	}
	mixed := result("2026-10", true, m, group{"AWS Lambda", "Usage", "1"}, group{"AWS Lambda", "DiscountedUsage", "1"})
	mixed.Groups[1].Metrics[m] = cetypes.MetricValue{Amount: aws.String("1"), Unit: aws.String("EUR")}
	bad["mixed currencies"] = mixed
	for name, r := range bad {
		t.Run(name, func(t *testing.T) {
			ce := &fakeCE{results: []cetypes.ResultByTime{r}}
			res := fetch(t, newTestService(t, ce), 10, "2026-10")
			if res.GetOutcome() != billingv1.Outcome_OUTCOME_INVALID_RESPONSE || res.GetRequests() != 1 || len(res.GetLines()) != 0 {
				t.Errorf("got %v, %d requests, %d lines; want OUTCOME_INVALID_RESPONSE, 1, none", res.GetOutcome(), res.GetRequests(), len(res.GetLines()))
			}
		})
	}
}

func TestFetchBadMonths(t *testing.T) {
	s := newTestService(t, &fakeCE{})
	srv := httptest.NewServer(httptestMux(s))
	defer srv.Close()
	client := billingv1connect.NewBillingServiceClient(srv.Client(), srv.URL)
	for _, months := range [][]string{nil, {"2026-10", "2026-09"}, {"2026/10"}, {"2026-08", "2026-09", "2026-10"}} {
		_, err := client.Fetch(context.Background(), connect.NewRequest(&billingv1.FetchRequest{Months: months, MaxRequests: 10}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("months %q: %v, want invalid_argument", months, err)
		}
	}
}

func TestChargeTypeOf(t *testing.T) {
	for rt, want := range map[string]billingv1.ChargeType{
		"Usage": billingv1.ChargeType_CHARGE_TYPE_USAGE, "SavingsPlanCoveredUsage": billingv1.ChargeType_CHARGE_TYPE_USAGE,
		"Credit": billingv1.ChargeType_CHARGE_TYPE_CREDIT, "Refund": billingv1.ChargeType_CHARGE_TYPE_REFUND,
		"Tax": billingv1.ChargeType_CHARGE_TYPE_TAX, "Support": billingv1.ChargeType_CHARGE_TYPE_SUPPORT,
		"RIFee": billingv1.ChargeType_CHARGE_TYPE_FEE, "SavingsPlanRecurringFee": billingv1.ChargeType_CHARGE_TYPE_FEE,
		"BundledDiscount": billingv1.ChargeType_CHARGE_TYPE_OTHER, "SavingsPlanNegation": billingv1.ChargeType_CHARGE_TYPE_OTHER,
	} {
		if got := chargeTypeOf(rt); got != want {
			t.Errorf("chargeTypeOf(%q) = %v, want %v", rt, got, want)
		}
	}
}

func TestChecks(t *testing.T) {
	for _, m := range []string{"NetUnblendedCost", "BlendedCost", "BilledCost", "PublicOnDemandCost"} {
		if err := CheckMetric(m); err != nil {
			t.Errorf("CheckMetric(%q): %v", m, err)
		}
	}
	for _, m := range []string{"UsageQuantity", "NormalizedUsageAmount", "EstimatedContractedCost", "netunblendedcost", ""} {
		if CheckMetric(m) == nil {
			t.Errorf("CheckMetric(%q) accepts it", m)
		}
	}
	for _, v := range []string{"arn:aws:billing::123456789012:billingview/primary", "arn:aws:billing::123456789012:billingview/custom-1a2b3c4d"} {
		if err := CheckBillingViewARN(v); err != nil {
			t.Errorf("CheckBillingViewARN(%q): %v", v, err)
		}
	}
	for _, v := range []string{"arn:aws:iam::123456789012:role/x", "arn:aws:billing::12345:billingview/primary", "primary"} {
		if CheckBillingViewARN(v) == nil {
			t.Errorf("CheckBillingViewARN(%q) accepts it", v)
		}
	}
	if CheckRoleARN("arn:aws:iam::123456789012:role/my-billing") != nil || CheckRoleARN("arn:aws:iam::123:role/x") == nil {
		t.Error("CheckRoleARN")
	}
	if CheckProvider("AWS prod") != nil || CheckProvider("") == nil || CheckProvider("a\nb") == nil {
		t.Error("CheckProvider")
	}
	if CheckServiceSuffix(" (prod)") != nil || CheckServiceSuffix("\t") == nil {
		t.Error("CheckServiceSuffix")
	}
}

type fakeMetadata struct {
	suffix string
	token  string
	err    error
}

func (f *fakeMetadata) GetWithContext(_ context.Context, suffix string) (string, error) {
	f.suffix = suffix
	return f.token, f.err
}

func TestGoogleIDToken(t *testing.T) {
	md := &fakeMetadata{token: " eyJ.token \n"}
	b, err := GoogleIDToken{Client: md, Audience: "arn:aws:iam::123456789012:role/r"}.GetIdentityToken()
	if err != nil || string(b) != "eyJ.token" {
		t.Errorf("token %q, %v", b, err)
	}
	if want := "instance/service-accounts/default/identity?audience=arn%3Aaws%3Aiam%3A%3A123456789012%3Arole%2Fr&format=full"; md.suffix != want {
		t.Errorf("suffix %q, want %q", md.suffix, want)
	}
	if _, err := (GoogleIDToken{Client: &fakeMetadata{}}).GetIdentityToken(); err == nil {
		t.Error("an empty token is accepted")
	}
}
