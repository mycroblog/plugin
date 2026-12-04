package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"

	billingv1 "github.com/mycroblog/plugin/gen/my/plugin/billing/v1"
	"github.com/mycroblog/plugin/gen/my/plugin/billing/v1/billingv1connect"
)

// Consumer reads Neon's daily consumption; *Client is one.
type Consumer interface {
	Consumption(ctx context.Context, from, to time.Time, maxRequests int) ([]Day, int, error)
}

// Service implements BillingService.Fetch with Neon's consumption and the prices of its plans.
type Service struct {
	// Neon is nil when the plugin has no credentials: every billed call then answers OUTCOME_PERMISSION.
	Neon  Consumer
	Rates map[string]prices
	// FinalAfter is how long after the end of a month (UTC) its lines are final.
	FinalAfter time.Duration
	Now        func() time.Time
	Logger     *slog.Logger
}

// NewHandler returns the path and the handler of BillingService.
func NewHandler(s *Service, opts ...connect.HandlerOption) (string, http.Handler) {
	return billingv1connect.NewBillingServiceHandler(s, opts...)
}

// provider is the provider that the server shows every line under, whatever its plugin_billing_provider.
const provider = "Neon"

// The services of the lines, each with its category.
const (
	serviceCompute         = "Neon Compute"
	serviceStorage         = "Neon Storage"
	serviceInstantRestore  = "Neon Instant Restore"
	serviceSnapshots       = "Neon Snapshots"
	serviceExtraBranches   = "Neon Extra Branches"
	servicePublicTransfer  = "Neon Public Network Transfer"
	servicePrivateTransfer = "Neon Private Network Transfer"
	serviceFunctions       = "Neon Functions"
	serviceObjectStorage   = "Neon Object Storage"
)

var categories = map[string]billingv1.Category{
	serviceCompute:         billingv1.Category_CATEGORY_DATABASE,
	serviceStorage:         billingv1.Category_CATEGORY_DATABASE,
	serviceInstantRestore:  billingv1.Category_CATEGORY_DATABASE,
	serviceSnapshots:       billingv1.Category_CATEGORY_DATABASE,
	serviceExtraBranches:   billingv1.Category_CATEGORY_DATABASE,
	servicePublicTransfer:  billingv1.Category_CATEGORY_NETWORK,
	servicePrivateTransfer: billingv1.Category_CATEGORY_NETWORK,
	serviceFunctions:       billingv1.Category_CATEGORY_COMPUTE,
	serviceObjectStorage:   billingv1.Category_CATEGORY_STORAGE,
}

func (s *Service) Fetch(ctx context.Context, req *connect.Request[billingv1.FetchRequest]) (*connect.Response[billingv1.FetchResponse], error) {
	start := time.Now()
	res, err := s.fetch(ctx, req.Msg)
	if err != nil {
		return nil, err
	}
	attrs := []any{
		slog.Any("months", req.Msg.GetMonths()), slog.String("outcome", res.GetOutcome().String()),
		slog.Int("lines", len(res.GetLines())), slog.Int("requests", int(res.GetRequests())), slog.Duration("duration", time.Since(start)),
	}
	if res.GetOutcome() == billingv1.Outcome_OUTCOME_OK {
		s.Logger.Info("billing fetch", attrs...)
	}
	return connect.NewResponse(res), nil
}

func (s *Service) fetch(ctx context.Context, req *billingv1.FetchRequest) (*billingv1.FetchResponse, error) {
	months, err := parseMonths(req.GetMonths())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	fail := func(o billingv1.Outcome, requests int, why error) *billingv1.FetchResponse {
		s.Logger.Warn("billing fetch failed", slog.Any("months", req.GetMonths()), slog.String("outcome", o.String()), slog.Int("requests", requests), slog.Any("error", why))
		return &billingv1.FetchResponse{Outcome: o, Requests: int32(requests)}
	}
	if req.GetMaxRequests() <= 0 {
		return fail(billingv1.Outcome_OUTCOME_REQUEST_CAP, 0, errors.New("max_requests is 0")), nil
	}
	if s.Neon == nil {
		return fail(billingv1.Outcome_OUTCOME_PERMISSION, 0, errors.New("no API key or organization: see -api-key-file and -org-id")), nil
	}

	now := s.Now().UTC()
	from := months[0]
	tomorrow := now.Truncate(24*time.Hour).AddDate(0, 0, 1)
	to := months[len(months)-1].AddDate(0, 1, 0)
	if tomorrow.Before(to) {
		to = tomorrow
	}
	if !to.After(from) {
		// Months to come: nothing is used yet.
		return &billingv1.FetchResponse{Outcome: billingv1.Outcome_OUTCOME_OK}, nil
	}
	if now.Sub(from) > dailyWindow {
		return fail(billingv1.Outcome_OUTCOME_NOT_FOUND, 0, fmt.Errorf("Neon keeps daily consumption for 60 days, and %s starts earlier", from.Format("2006-01"))), nil
	}

	days, requests, err := s.Neon.Consumption(ctx, from, to, int(req.GetMaxRequests()))
	if err != nil {
		return fail(outcomeOf(err), requests, err), nil
	}
	lines, err := s.lines(days, months, now)
	if err != nil {
		return fail(billingv1.Outcome_OUTCOME_INVALID_RESPONSE, requests, err), nil
	}
	return &billingv1.FetchResponse{Outcome: billingv1.Outcome_OUTCOME_OK, Lines: lines, Requests: int32(requests)}, nil
}

// parseMonths returns the first instant (UTC) of each month: one or two, YYYY-MM, oldest first.
func parseMonths(in []string) ([]time.Time, error) {
	if len(in) == 0 || len(in) > 2 {
		return nil, fmt.Errorf("%d months, not one or two", len(in))
	}
	out := make([]time.Time, len(in))
	for i, m := range in {
		t, err := time.Parse("2006-01", m)
		if err != nil {
			return nil, fmt.Errorf("month %q is not YYYY-MM", m)
		}
		if i > 0 && !t.After(out[i-1]) {
			return nil, errors.New("the months are not oldest first")
		}
		out[i] = t
	}
	return out, nil
}

// outcomeOf maps an error of Neon to the outcome the server acts on.
func outcomeOf(err error) billingv1.Outcome {
	var apiErr *APIError
	switch {
	case errors.Is(err, ErrRequestCap):
		return billingv1.Outcome_OUTCOME_REQUEST_CAP
	case errors.Is(err, ErrInvalidResponse):
		return billingv1.Outcome_OUTCOME_INVALID_RESPONSE
	case errors.As(err, &apiErr):
		switch {
		case apiErr.Status == http.StatusUnauthorized:
			return billingv1.Outcome_OUTCOME_PERMISSION
		case apiErr.Status == http.StatusForbidden:
			// Neon answers 403 to an organization on a plan without consumption history (Free).
			return billingv1.Outcome_OUTCOME_NOT_ENABLED
		case apiErr.Status == http.StatusNotFound:
			// The key's account is not a member of the organization.
			return billingv1.Outcome_OUTCOME_NOT_FOUND
		case apiErr.Status == http.StatusTooManyRequests:
			return billingv1.Outcome_OUTCOME_THROTTLED
		case apiErr.Status >= 500:
			return billingv1.Outcome_OUTCOME_UNAVAILABLE
		}
		return billingv1.Outcome_OUTCOME_INVALID_RESPONSE
	}
	// A network error, a timeout, or the end of the call.
	return billingv1.Outcome_OUTCOME_UNAVAILABLE
}

// usage is what a project used in a month.
type usage struct {
	plan     string // that of its latest day
	lastDay  time.Time
	transfer *big.Rat // public and object storage, in bytes, against the included transfer
}

// lines prices the days of the months, and sums them by month and service.
func (s *Service) lines(days []Day, months []time.Time, now time.Time) ([]*billingv1.CostLine, error) {
	type key struct {
		month   time.Time
		service string
	}
	amounts := map[key]*big.Rat{}
	add := func(month time.Time, service string, v *big.Rat) {
		if v.Sign() == 0 {
			return
		}
		k := key{month, service}
		if amounts[k] == nil {
			amounts[k] = new(big.Rat)
		}
		amounts[k].Add(amounts[k], v)
	}
	mul := func(a, b *big.Rat) *big.Rat { return new(big.Rat).Mul(a, b) }

	type projectMonth struct {
		project string
		month   time.Time
	}
	used := map[projectMonth]*usage{}
	lastDay := map[time.Time]time.Time{}

	for _, d := range days {
		month := monthOf(d.Date, months)
		if month.IsZero() {
			continue
		}
		p, ok := s.Rates[d.Plan]
		if !ok {
			return nil, fmt.Errorf("project %s is on the plan %q, which has no rates: give them in -rates-file", d.Project, d.Plan)
		}
		m := func(name string) *big.Rat {
			if v, ok := d.Metrics[name]; ok {
				return v
			}
			return new(big.Rat)
		}
		add(month, serviceCompute, mul(m(metricCompute), p.computeCUSecond))
		add(month, serviceStorage, mul(new(big.Rat).Add(m(metricRootStorage), m(metricChildStorage)), p.storageByteMonth))
		add(month, serviceInstantRestore, mul(m(metricInstantRestore), p.instantRestoreByteMonth))
		add(month, serviceSnapshots, mul(m(metricSnapshots), p.snapshotByteMonth))
		add(month, serviceObjectStorage, mul(m(metricObjectStorage), p.objectStorageByteMonth))
		add(month, servicePrivateTransfer, mul(m(metricPrivateTransfer), p.privateTransferByte))
		fn := mul(m(metricFnActive), p.fnActiveMicrosecond)
		fn.Add(fn, mul(m(metricFnWaiting), p.fnWaitingMicrosecond))
		fn.Add(fn, mul(m(metricFnInvocations), p.fnInvocation))
		add(month, serviceFunctions, fn)
		// The metric counts every child branch's hours; those of the included ones, all day long, are free.
		extra := new(big.Rat).Sub(m(metricExtraBranches), mul(p.includedChildBranches, big.NewRat(24, 1)))
		if extra.Sign() > 0 {
			add(month, serviceExtraBranches, mul(extra, p.extraBranchHour))
		}

		pm := projectMonth{d.Project, month}
		u := used[pm]
		if u == nil {
			u = &usage{transfer: new(big.Rat)}
			used[pm] = u
		}
		if !d.Date.Before(u.lastDay) {
			u.plan, u.lastDay = d.Plan, d.Date
		}
		u.transfer.Add(u.transfer, m(metricPublicTransfer))
		u.transfer.Add(u.transfer, m(metricObjectTransfer))
		if d.Date.After(lastDay[month]) {
			lastDay[month] = d.Date
		}
	}
	// The included transfer is per project and month.
	for pm, u := range used {
		p := s.Rates[u.plan]
		billed := new(big.Rat).Sub(u.transfer, p.publicTransferIncluded)
		if billed.Sign() > 0 {
			add(pm.month, servicePublicTransfer, mul(billed, p.publicTransferByte))
		}
	}

	lines := make([]*billingv1.CostLine, 0, len(amounts))
	for k, v := range amounts {
		end := k.month.AddDate(0, 1, 0)
		final := !now.Before(end.Add(s.FinalAfter))
		covered := lastDay[k.month]
		if final {
			covered = end.AddDate(0, 0, -1)
		}
		lines = append(lines, &billingv1.CostLine{
			Month:        k.month.Format("2006-01"),
			CoveredStart: k.month.Format(time.DateOnly),
			CoveredEnd:   covered.Format(time.DateOnly),
			Service:      k.service,
			ChargeType:   billingv1.ChargeType_CHARGE_TYPE_USAGE,
			Category:     categories[k.service],
			Amount:       decimal(v),
			Currency:     "USD",
			Final:        final,
			Provider:     provider,
		})
	}
	sort.Slice(lines, func(i, j int) bool {
		if lines[i].Month != lines[j].Month {
			return lines[i].Month < lines[j].Month
		}
		return lines[i].Service < lines[j].Service
	})
	return lines, nil
}

// monthOf returns the month of months that holds t, or the zero time.
func monthOf(t time.Time, months []time.Time) time.Time {
	for _, m := range months {
		if !t.Before(m) && t.Before(m.AddDate(0, 1, 0)) {
			return m
		}
	}
	return time.Time{}
}

// decimal writes r with 12 decimals at most, without trailing zeros. The prices divide by 3600 and 744, so an exact
// decimal may not exist; 12 decimals keep the rounding far below a cent.
func decimal(r *big.Rat) string {
	s := r.FloatString(12)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s
}
