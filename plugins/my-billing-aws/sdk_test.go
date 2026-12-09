package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/costexplorer"

	billingv1 "github.com/mycroblog/plugin/gen/my/plugin/billing/v1"
)

func httptestMux(s *Service) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle(NewHandler(s))
	return mux
}

// fakeEndpoint is Cost Explorer over HTTP, the JSON 1.1 protocol, on a local server: it checks what the SDK sends,
// and answers status and body.
type fakeEndpoint struct {
	status int
	code   string
	body   string

	mu     sync.Mutex
	bodies []map[string]any
	calls  int
}

func (f *fakeEndpoint) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	if got := r.Header.Get("X-Amz-Target"); got != "AWSInsightsIndexService.GetCostAndUsage" {
		http.Error(w, "unexpected target "+got, http.StatusBadRequest)
		return
	}
	b, _ := io.ReadAll(r.Body)
	var body map[string]any
	if err := json.Unmarshal(b, &body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.bodies = append(f.bodies, body)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	if f.code != "" {
		w.Header().Set("X-Amzn-ErrorType", f.code)
		w.WriteHeader(f.status)
		fmt.Fprintf(w, `{"__type":%q,"Message":"fake %s"}`, f.code, f.code)
		return
	}
	if f.status != 0 {
		w.WriteHeader(f.status)
	}
	io.WriteString(w, f.body)
}

// sdkService is a Service with the SDK's client of Cost Explorer, as NewCostExplorer makes it, on f.
func sdkService(t *testing.T, f *fakeEndpoint) *Service {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	creds := credentials.NewStaticCredentialsProvider("AKID", "SECRET", "")
	client := costexplorer.New(costexplorer.Options{
		Region:       Region,
		Credentials:  creds,
		BaseEndpoint: aws.String(srv.URL),
		Retryer:      aws.NopRetryer{},
	})
	s := newTestService(t, client)
	s.Credentials = creds
	return s
}

func TestSDKRequestAndAnswer(t *testing.T) {
	f := &fakeEndpoint{body: `{"GroupDefinitions":[{"Type":"DIMENSION","Key":"SERVICE"},{"Type":"DIMENSION","Key":"RECORD_TYPE"}],
		"ResultsByTime":[{"TimePeriod":{"Start":"2026-10-01","End":"2026-10-22"},"Total":{},"Estimated":true,
		"Groups":[{"Keys":["Amazon Simple Storage Service","Usage"],"Metrics":{"NetUnblendedCost":{"Amount":"12.3456789012","Unit":"USD"}}}]}],
		"DimensionValueAttributes":[]}`}
	s := sdkService(t, f)
	e, err := parseExpression([]byte(`{"Not":{"Dimensions":{"Key":"RECORD_TYPE","Values":["Credit"]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	s.Filter, err = Filters{Tags: []string{"env=prod,staging"}, Expression: e}.Build()
	if err != nil {
		t.Fatal(err)
	}
	s.BillingView = "arn:aws:billing::123456789012:billingview/primary"
	res := fetch(t, s, 10, "2026-10")
	if res.GetOutcome() != billingv1.Outcome_OUTCOME_OK || len(res.GetLines()) != 1 || res.GetLines()[0].GetAmount() != "12.3456789012" {
		t.Fatalf("got %v and %v", res.GetOutcome(), res.GetLines())
	}
	got, _ := json.Marshal(f.bodies[0])
	want := `{"BillingViewArn":"arn:aws:billing::123456789012:billingview/primary",` +
		`"Filter":{"And":[{"Tags":{"Key":"env","MatchOptions":["EQUALS"],"Values":["prod","staging"]}},{"Not":{"Dimensions":{"Key":"RECORD_TYPE","Values":["Credit"]}}}]},` +
		`"Granularity":"MONTHLY","GroupBy":[{"Key":"SERVICE","Type":"DIMENSION"},{"Key":"RECORD_TYPE","Type":"DIMENSION"}],` +
		`"Metrics":["NetUnblendedCost"],"TimePeriod":{"End":"2026-10-22","Start":"2026-10-01"}}`
	if string(got) != want {
		t.Errorf("request body\n%s\nwant\n%s", got, want)
	}
}

func TestSDKErrors(t *testing.T) {
	for _, c := range []struct {
		status int
		code   string
		want   billingv1.Outcome
	}{
		{400, "AccessDeniedException", billingv1.Outcome_OUTCOME_PERMISSION},
		{403, "UnrecognizedClientException", billingv1.Outcome_OUTCOME_PERMISSION},
		{400, "DataUnavailableException", billingv1.Outcome_OUTCOME_NOT_ENABLED},
		{400, "BillExpirationException", billingv1.Outcome_OUTCOME_NOT_FOUND},
		{400, "ResourceNotFoundException", billingv1.Outcome_OUTCOME_NOT_FOUND},
		{400, "BillingViewHealthStatusException", billingv1.Outcome_OUTCOME_NOT_ENABLED},
		{400, "LimitExceededException", billingv1.Outcome_OUTCOME_THROTTLED},
		{400, "ThrottlingException", billingv1.Outcome_OUTCOME_THROTTLED},
		{400, "ValidationException", billingv1.Outcome_OUTCOME_INVALID_RESPONSE},
		{500, "InternalFailure", billingv1.Outcome_OUTCOME_UNAVAILABLE},
		{503, "ServiceUnavailable", billingv1.Outcome_OUTCOME_UNAVAILABLE},
		{502, "", billingv1.Outcome_OUTCOME_UNAVAILABLE},
	} {
		t.Run(fmt.Sprint(c.status, c.code), func(t *testing.T) {
			f := &fakeEndpoint{status: c.status, code: c.code, body: "<html>bad gateway</html>"}
			res := fetch(t, sdkService(t, f), 10, "2026-10")
			// The SDK does not retry: one call, one request.
			if res.GetOutcome() != c.want || res.GetRequests() != 1 || f.calls != 1 {
				t.Errorf("got %v, %d requests, %d calls; want %v, 1, 1", res.GetOutcome(), res.GetRequests(), f.calls, c.want)
			}
		})
	}
	t.Run("not JSON", func(t *testing.T) {
		f := &fakeEndpoint{body: "<html>"}
		if res := fetch(t, sdkService(t, f), 10, "2026-10"); res.GetOutcome() != billingv1.Outcome_OUTCOME_INVALID_RESPONSE {
			t.Errorf("outcome = %v, want OUTCOME_INVALID_RESPONSE", res.GetOutcome())
		}
	})
	t.Run("unreachable", func(t *testing.T) {
		closed := httptest.NewServer(http.NotFoundHandler())
		closed.Close()
		s := sdkService(t, &fakeEndpoint{})
		s.Timeout = 2 * time.Second
		s.CE = costexplorer.New(costexplorer.Options{
			Region: Region, Credentials: credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
			BaseEndpoint: aws.String(closed.URL), Retryer: aws.NopRetryer{},
		})
		if res := fetch(t, s, 10, "2026-10"); res.GetOutcome() != billingv1.Outcome_OUTCOME_UNAVAILABLE || res.GetRequests() != 1 {
			t.Errorf("got %v and %d requests, want OUTCOME_UNAVAILABLE and 1", res.GetOutcome(), res.GetRequests())
		}
	})
}
