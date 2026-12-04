package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	billingv1 "github.com/mycroblog/plugin/gen/my/plugin/billing/v1"
	"github.com/mycroblog/plugin/gen/my/plugin/billing/v1/billingv1connect"
)

// noCap is the max_requests that means no cap.
const noCap = math.MaxInt32

// Service implements BillingService.Fetch with the lines of its upstreams, all or none: one failing upstream fails the
// call, so that the server keeps the costs it imported rather than taking the upstream's as gone.
type Service struct {
	// Upstreams are called all at once when max_requests is noCap, and one after the other, in this order, with what
	// is left of max_requests otherwise. None makes every billed call answer OUTCOME_NOT_ENABLED.
	Upstreams []Upstream
	Logger    *slog.Logger
}

// NewHandler returns the path and the handler of BillingService.
func NewHandler(s *Service, opts ...connect.HandlerOption) (string, http.Handler) {
	return billingv1connect.NewBillingServiceHandler(s, opts...)
}

func (s *Service) Fetch(ctx context.Context, req *connect.Request[billingv1.FetchRequest]) (*connect.Response[billingv1.FetchResponse], error) {
	start := time.Now()
	res := s.fetch(ctx, req.Msg)
	if res.GetOutcome() == billingv1.Outcome_OUTCOME_OK {
		s.Logger.Info("billing fetch", slog.Any("months", req.Msg.GetMonths()), slog.Int("lines", len(res.GetLines())),
			slog.Int("requests", int(res.GetRequests())), slog.Duration("duration", time.Since(start)))
	}
	return connect.NewResponse(res), nil
}

// result is the answer of an upstream, made safe to add up: its outcome is one the server knows, and its requests are
// within what it was allowed.
type result struct {
	outcome  billingv1.Outcome
	lines    []*billingv1.CostLine
	requests int32
	bytes    int64
	err      error // why the outcome is not OK, for the logs
}

func (s *Service) fetch(ctx context.Context, req *billingv1.FetchRequest) *billingv1.FetchResponse {
	maxRequests := req.GetMaxRequests()
	if maxRequests <= 0 {
		return s.fail(req, billingv1.Outcome_OUTCOME_REQUEST_CAP, 0, 0, errors.New("max_requests is 0"))
	}
	if len(s.Upstreams) == 0 {
		return s.fail(req, billingv1.Outcome_OUTCOME_NOT_ENABLED, 0, 0, errors.New("no upstreams: see -config-file"))
	}

	results := make([]result, len(s.Upstreams))
	called := len(s.Upstreams)
	if maxRequests == noCap {
		var wg sync.WaitGroup
		for i, u := range s.Upstreams {
			wg.Go(func() { results[i] = call(ctx, u, req.GetMonths(), noCap) })
		}
		wg.Wait()
	} else {
		left := maxRequests
		for i, u := range s.Upstreams {
			if left == 0 {
				results[i] = result{outcome: billingv1.Outcome_OUTCOME_REQUEST_CAP, err: fmt.Errorf("max_requests %d is spent before it", maxRequests)}
				called = i + 1
				break
			}
			results[i] = call(ctx, u, req.GetMonths(), left)
			left -= results[i].requests
			if results[i].outcome != billingv1.Outcome_OUTCOME_OK {
				// The call fails whatever the rest answer: spend nothing more.
				called = i + 1
				break
			}
		}
	}

	var requests int64
	var bytes int64
	failed := -1
	for i, r := range results[:called] {
		requests += int64(r.requests)
		bytes = addSaturating(bytes, r.bytes)
		if r.outcome == billingv1.Outcome_OUTCOME_OK {
			continue
		}
		u := s.Upstreams[i]
		s.Logger.Warn("upstream failed", slog.String("provider", u.Provider), slog.String("address", u.Address),
			slog.String("outcome", r.outcome.String()), slog.Int("requests", int(r.requests)), slog.Any("error", r.err))
		if failed < 0 || retryable(results[failed].outcome) && !retryable(r.outcome) {
			failed = i
		}
	}
	// Each upstream was allowed max_requests when there is no cap: their sum may be above it.
	requests = min(requests, int64(maxRequests))
	if failed >= 0 {
		u := s.Upstreams[failed]
		return s.fail(req, results[failed].outcome, int32(requests), bytes, fmt.Errorf("%s (%s): %w", u.Provider, u.Address, results[failed].err))
	}

	lines, err := s.merge(results)
	if err != nil {
		return s.fail(req, billingv1.Outcome_OUTCOME_INVALID_RESPONSE, int32(requests), bytes, err)
	}
	return &billingv1.FetchResponse{Outcome: billingv1.Outcome_OUTCOME_OK, Lines: lines, Requests: int32(requests), BytesBilled: bytes}
}

func (s *Service) fail(req *billingv1.FetchRequest, o billingv1.Outcome, requests int32, bytes int64, why error) *billingv1.FetchResponse {
	s.Logger.Warn("billing fetch failed", slog.Any("months", req.GetMonths()), slog.String("outcome", o.String()),
		slog.Int("requests", int(requests)), slog.Any("error", why))
	return &billingv1.FetchResponse{Outcome: o, Requests: requests, BytesBilled: bytes}
}

// retryable says whether the server calls again soon after the outcome. A failure it does not retry is the better one
// to report: retrying the call cannot fix it, and would bill the other upstreams again.
func retryable(o billingv1.Outcome) bool {
	return o == billingv1.Outcome_OUTCOME_THROTTLED || o == billingv1.Outcome_OUTCOME_UNAVAILABLE
}

// call asks an upstream for the months with maxRequests at most.
func call(ctx context.Context, u Upstream, months []string, maxRequests int32) result {
	res, err := u.Client.Fetch(ctx, connect.NewRequest(&billingv1.FetchRequest{Months: months, MaxRequests: maxRequests}))
	if err != nil {
		// The upstream may have made billed requests before the error; it cannot say how many.
		return result{outcome: billingv1.Outcome_OUTCOME_UNAVAILABLE, err: err}
	}
	r := result{outcome: res.Msg.GetOutcome(), lines: res.Msg.GetLines(), requests: res.Msg.GetRequests(), bytes: max(res.Msg.GetBytesBilled(), 0)}
	switch {
	case r.requests < 0 || r.requests > maxRequests:
		r.requests = min(max(r.requests, 0), maxRequests)
		r.outcome = billingv1.Outcome_OUTCOME_INVALID_RESPONSE
		r.err = fmt.Errorf("%d billed requests, out of 0 to max_requests %d", res.Msg.GetRequests(), maxRequests)
	case r.outcome == billingv1.Outcome_OUTCOME_OK:
	case billingv1.Outcome_name[int32(r.outcome)] == "" || r.outcome == billingv1.Outcome_OUTCOME_UNSPECIFIED:
		r.err = fmt.Errorf("outcome %d is not one of the protocol", r.outcome)
		r.outcome = billingv1.Outcome_OUTCOME_INVALID_RESPONSE
	default:
		r.err = errors.New("the upstream answered it")
	}
	return r
}

// merge returns the lines of every upstream, with its provider on those that name none. Two lines of one provider,
// month, service, and charge type make the response invalid: the server would refuse it anyway.
func (s *Service) merge(results []result) ([]*billingv1.CostLine, error) {
	type key struct {
		provider, month, service string
		chargeType               billingv1.ChargeType
	}
	from := map[key]int{}
	var lines []*billingv1.CostLine
	for i, r := range results {
		u := s.Upstreams[i]
		for j, l := range r.lines {
			if strings.TrimSpace(l.GetProvider()) == "" {
				l.Provider = u.Provider
			}
			k := key{strings.TrimSpace(l.GetProvider()), l.GetMonth(), l.GetService(), l.GetChargeType()}
			if prev, ok := from[k]; ok {
				return nil, fmt.Errorf("%s (%s): line %d: provider %q, month %s, service %q, and charge type %s, which %s (%s) has too",
					u.Provider, u.Address, j, k.provider, k.month, k.service, k.chargeType, s.Upstreams[prev].Provider, s.Upstreams[prev].Address)
			}
			from[k] = i
			lines = append(lines, l)
		}
	}
	return lines, nil
}

func addSaturating(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}
