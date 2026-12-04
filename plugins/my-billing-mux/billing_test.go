package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"connectrpc.com/connect"

	billingv1 "github.com/mycroblog/plugin/gen/my/plugin/billing/v1"
	"github.com/mycroblog/plugin/gen/my/plugin/billing/v1/billingv1connect"
)

// fakeUpstream answers Fetch with answer, and records the max_requests of each call.
type fakeUpstream struct {
	answer func(*billingv1.FetchRequest) (*billingv1.FetchResponse, error)

	mu    sync.Mutex
	calls []int32
}

func (f *fakeUpstream) Fetch(_ context.Context, req *connect.Request[billingv1.FetchRequest]) (*connect.Response[billingv1.FetchResponse], error) {
	f.mu.Lock()
	f.calls = append(f.calls, req.Msg.GetMaxRequests())
	f.mu.Unlock()
	res, err := f.answer(req.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

func (f *fakeUpstream) maxRequests() []int32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int32(nil), f.calls...)
}

// answers returns an answer of outcome o, requests, and lines.
func answers(o billingv1.Outcome, requests int32, lines ...*billingv1.CostLine) func(*billingv1.FetchRequest) (*billingv1.FetchResponse, error) {
	return func(*billingv1.FetchRequest) (*billingv1.FetchResponse, error) {
		return &billingv1.FetchResponse{Outcome: o, Requests: requests, Lines: lines, BytesBilled: int64(requests) * 10}, nil
	}
}

func line(provider, service string) *billingv1.CostLine {
	return &billingv1.CostLine{
		Month: "2026-11", CoveredStart: "2026-11-01", CoveredEnd: "2026-11-20", Service: service,
		ChargeType: billingv1.ChargeType_CHARGE_TYPE_USAGE, Category: billingv1.Category_CATEGORY_COMPUTE,
		Amount: "1.5", Currency: "USD", Provider: provider,
	}
}

// newService serves each fake as an upstream, with its provider.
func newService(t *testing.T, providers []string, fakes ...*fakeUpstream) *Service {
	t.Helper()
	s := &Service{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for i, f := range fakes {
		mux := http.NewServeMux()
		mux.Handle(billingv1connect.NewBillingServiceHandler(f))
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		u, err := Dial(UpstreamConfig{Provider: providers[i], Address: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		s.Upstreams = append(s.Upstreams, u)
	}
	return s
}

func fetch(t *testing.T, s *Service, maxRequests int32) *billingv1.FetchResponse {
	t.Helper()
	res, err := s.Fetch(context.Background(), connect.NewRequest(&billingv1.FetchRequest{Months: []string{"2026-10", "2026-11"}, MaxRequests: maxRequests}))
	if err != nil {
		t.Fatal(err)
	}
	return res.Msg
}

func TestFetchMerges(t *testing.T) {
	a := &fakeUpstream{answer: answers(billingv1.Outcome_OUTCOME_OK, 2, line("", "Compute"), line("Fly.io", "Compute"))}
	b := &fakeUpstream{answer: answers(billingv1.Outcome_OUTCOME_OK, 3, line("", "Compute"))}
	res := fetch(t, newService(t, []string{"Hetzner", "Neon"}, a, b), noCap)

	if res.GetOutcome() != billingv1.Outcome_OUTCOME_OK || res.GetRequests() != 5 || res.GetBytesBilled() != 50 {
		t.Fatalf("outcome %s, %d requests, %d bytes; want OK, 5, 50", res.GetOutcome(), res.GetRequests(), res.GetBytesBilled())
	}
	var got []string
	for _, l := range res.GetLines() {
		got = append(got, l.GetProvider()+"/"+l.GetService())
	}
	want := []string{"Hetzner/Compute", "Fly.io/Compute", "Neon/Compute"}
	if len(got) != len(want) {
		t.Fatalf("lines %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("lines %v, want %v", got, want)
		}
	}
	for _, f := range []*fakeUpstream{a, b} {
		if c := f.maxRequests(); len(c) != 1 || c[0] != noCap {
			t.Errorf("max_requests of the calls %v, want [%d]", c, noCap)
		}
	}
}

func TestFetchWithoutRequests(t *testing.T) {
	a := &fakeUpstream{answer: answers(billingv1.Outcome_OUTCOME_OK, 0)}
	res := fetch(t, newService(t, []string{"A"}, a), 0)
	if res.GetOutcome() != billingv1.Outcome_OUTCOME_REQUEST_CAP || res.GetRequests() != 0 || len(a.maxRequests()) != 0 {
		t.Fatalf("outcome %s, %d requests, calls %v; want REQUEST_CAP, 0, none", res.GetOutcome(), res.GetRequests(), a.maxRequests())
	}
}

func TestFetchWithoutUpstreams(t *testing.T) {
	if res := fetch(t, newService(t, nil), noCap); res.GetOutcome() != billingv1.Outcome_OUTCOME_NOT_ENABLED {
		t.Fatalf("outcome %s, want NOT_ENABLED", res.GetOutcome())
	}
}

func TestFetchFails(t *testing.T) {
	ok := func() *fakeUpstream {
		return &fakeUpstream{answer: answers(billingv1.Outcome_OUTCOME_OK, 1, line("", "Compute"))}
	}
	fails := func(o billingv1.Outcome) *fakeUpstream { return &fakeUpstream{answer: answers(o, 1)} }
	for _, tt := range []struct {
		name  string
		fakes []*fakeUpstream
		want  billingv1.Outcome
	}{
		{"one", []*fakeUpstream{ok(), fails(billingv1.Outcome_OUTCOME_PERMISSION)}, billingv1.Outcome_OUTCOME_PERMISSION},
		{"retryable after", []*fakeUpstream{fails(billingv1.Outcome_OUTCOME_UNAVAILABLE), fails(billingv1.Outcome_OUTCOME_NOT_FOUND)}, billingv1.Outcome_OUTCOME_NOT_FOUND},
		{"first of the retryable", []*fakeUpstream{fails(billingv1.Outcome_OUTCOME_THROTTLED), ok(), fails(billingv1.Outcome_OUTCOME_UNAVAILABLE)}, billingv1.Outcome_OUTCOME_THROTTLED},
		{"first of the others", []*fakeUpstream{fails(billingv1.Outcome_OUTCOME_BYTES_CAP), fails(billingv1.Outcome_OUTCOME_PERMISSION)}, billingv1.Outcome_OUTCOME_BYTES_CAP},
		{"unspecified", []*fakeUpstream{ok(), fails(billingv1.Outcome_OUTCOME_UNSPECIFIED)}, billingv1.Outcome_OUTCOME_INVALID_RESPONSE},
		{"unknown", []*fakeUpstream{ok(), fails(99)}, billingv1.Outcome_OUTCOME_INVALID_RESPONSE},
		{"error", []*fakeUpstream{ok(), {answer: func(*billingv1.FetchRequest) (*billingv1.FetchResponse, error) {
			return nil, connect.NewError(connect.CodeInternal, errors.New("boom"))
		}}}, billingv1.Outcome_OUTCOME_UNAVAILABLE},
	} {
		t.Run(tt.name, func(t *testing.T) {
			providers := make([]string, len(tt.fakes))
			for i := range providers {
				providers[i] = string(rune('A' + i))
			}
			res := fetch(t, newService(t, providers, tt.fakes...), noCap)
			if res.GetOutcome() != tt.want || len(res.GetLines()) != 0 {
				t.Fatalf("outcome %s with %d lines, want %s with none", res.GetOutcome(), len(res.GetLines()), tt.want)
			}
			// Every upstream was called, and the requests of those that answered are recorded.
			var want int32
			for _, f := range tt.fakes {
				if len(f.maxRequests()) != 1 {
					t.Errorf("an upstream was called %d times, not once", len(f.maxRequests()))
				}
				if res, err := f.answer(nil); err == nil {
					want += res.GetRequests()
				}
			}
			if res.GetRequests() != want {
				t.Errorf("%d requests, want %d", res.GetRequests(), want)
			}
		})
	}
}

func TestFetchCapped(t *testing.T) {
	t.Run("the rest of the budget", func(t *testing.T) {
		a := &fakeUpstream{answer: answers(billingv1.Outcome_OUTCOME_OK, 3, line("", "Compute"))}
		b := &fakeUpstream{answer: answers(billingv1.Outcome_OUTCOME_OK, 2, line("", "Compute"))}
		res := fetch(t, newService(t, []string{"A", "B"}, a, b), 5)
		if res.GetOutcome() != billingv1.Outcome_OUTCOME_OK || res.GetRequests() != 5 || len(res.GetLines()) != 2 {
			t.Fatalf("outcome %s, %d requests, %d lines; want OK, 5, 2", res.GetOutcome(), res.GetRequests(), len(res.GetLines()))
		}
		if ca, cb := a.maxRequests(), b.maxRequests(); len(ca) != 1 || ca[0] != 5 || len(cb) != 1 || cb[0] != 2 {
			t.Fatalf("max_requests %v and %v, want [5] and [2]", ca, cb)
		}
	})
	t.Run("spent", func(t *testing.T) {
		a := &fakeUpstream{answer: answers(billingv1.Outcome_OUTCOME_OK, 5, line("", "Compute"))}
		b := &fakeUpstream{answer: answers(billingv1.Outcome_OUTCOME_OK, 0)}
		res := fetch(t, newService(t, []string{"A", "B"}, a, b), 5)
		if res.GetOutcome() != billingv1.Outcome_OUTCOME_REQUEST_CAP || res.GetRequests() != 5 || len(b.maxRequests()) != 0 {
			t.Fatalf("outcome %s, %d requests, calls of B %v; want REQUEST_CAP, 5, none", res.GetOutcome(), res.GetRequests(), b.maxRequests())
		}
	})
	t.Run("stops at a failure", func(t *testing.T) {
		a := &fakeUpstream{answer: answers(billingv1.Outcome_OUTCOME_THROTTLED, 1)}
		b := &fakeUpstream{answer: answers(billingv1.Outcome_OUTCOME_OK, 0)}
		res := fetch(t, newService(t, []string{"A", "B"}, a, b), 5)
		if res.GetOutcome() != billingv1.Outcome_OUTCOME_THROTTLED || res.GetRequests() != 1 || len(b.maxRequests()) != 0 {
			t.Fatalf("outcome %s, %d requests, calls of B %v; want THROTTLED, 1, none", res.GetOutcome(), res.GetRequests(), b.maxRequests())
		}
	})
	t.Run("an upstream over its budget", func(t *testing.T) {
		a := &fakeUpstream{answer: answers(billingv1.Outcome_OUTCOME_OK, 9, line("", "Compute"))}
		res := fetch(t, newService(t, []string{"A"}, a), 5)
		if res.GetOutcome() != billingv1.Outcome_OUTCOME_INVALID_RESPONSE || res.GetRequests() != 5 {
			t.Fatalf("outcome %s, %d requests; want INVALID_RESPONSE, 5", res.GetOutcome(), res.GetRequests())
		}
	})
	t.Run("no more than max_requests in all", func(t *testing.T) {
		a := &fakeUpstream{answer: answers(billingv1.Outcome_OUTCOME_OK, noCap-1)}
		b := &fakeUpstream{answer: answers(billingv1.Outcome_OUTCOME_OK, 2)}
		if res := fetch(t, newService(t, []string{"A", "B"}, a, b), noCap); res.GetRequests() != noCap {
			t.Fatalf("%d requests, want %d", res.GetRequests(), noCap)
		}
	})
}

func TestFetchDuplicateLines(t *testing.T) {
	// The second upstream's line without a provider takes "A", which the first one's names.
	a := &fakeUpstream{answer: answers(billingv1.Outcome_OUTCOME_OK, 1, line("A", "Compute"))}
	b := &fakeUpstream{answer: answers(billingv1.Outcome_OUTCOME_OK, 1, line("", "Compute"))}
	res := fetch(t, newService(t, []string{"B", "A"}, a, b), noCap)
	if res.GetOutcome() != billingv1.Outcome_OUTCOME_INVALID_RESPONSE || res.GetRequests() != 2 || len(res.GetLines()) != 0 {
		t.Fatalf("outcome %s, %d requests, %d lines; want INVALID_RESPONSE, 2, none", res.GetOutcome(), res.GetRequests(), len(res.GetLines()))
	}
}
