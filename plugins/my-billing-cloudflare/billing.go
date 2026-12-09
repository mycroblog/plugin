package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/cloudflare/cloudflare-go/v7"

	billingv1 "github.com/mycroblog/plugin/gen/my/plugin/billing/v1"
	"github.com/mycroblog/plugin/gen/my/plugin/billing/v1/billingv1connect"
)

// Usage reads the billable usage of an account; *Client is one.
type Usage interface {
	Subscriptions(ctx context.Context) (covered bool, subs []Subscription, err error)
	Records(ctx context.Context, from, to time.Time) ([]Record, error)
}

// Service implements BillingService.Fetch with the billable usage of a Cloudflare account.
type Service struct {
	// Cloudflare is nil when the plugin has no credentials: every billed call then answers OUTCOME_PERMISSION.
	Cloudflare Usage
	Filter     Filter
	// Provider names the provider of every line; empty leaves it to the server's plugin_billing_provider.
	Provider string
	// ServiceSuffix is appended to the name of every line's service.
	ServiceSuffix string
	// FinalAfter is how long after a billing cycle ends a month whose last day it holds is final.
	FinalAfter time.Duration
	Now        func() time.Time
	Logger     *slog.Logger
}

// NewHandler returns the path and the handler of BillingService.
func NewHandler(s *Service, opts ...connect.HandlerOption) (string, http.Handler) {
	return billingv1connect.NewBillingServiceHandler(s, opts...)
}

// DefaultProvider is the provider of the lines unless -provider says otherwise.
const DefaultProvider = "Cloudflare"

// codeInvalidToken is the error code of Cloudflare's API that comes with HTTP 400 when the token is not valid.
const codeInvalidToken = 9106

// categories are the categories of the products of ServiceFamilyName, in lower case; any other is CATEGORY_OTHER.
// Cloudflare publishes no list of the families: R2, D1, and Workers are those of real accounts.
var categories = map[string]billingv1.Category{
	"workers":            billingv1.Category_CATEGORY_COMPUTE,
	"durable objects":    billingv1.Category_CATEGORY_COMPUTE,
	"queues":             billingv1.Category_CATEGORY_COMPUTE,
	"workers ai":         billingv1.Category_CATEGORY_COMPUTE,
	"browser rendering":  billingv1.Category_CATEGORY_COMPUTE,
	"r2":                 billingv1.Category_CATEGORY_STORAGE,
	"workers kv":         billingv1.Category_CATEGORY_STORAGE,
	"kv":                 billingv1.Category_CATEGORY_STORAGE,
	"images":             billingv1.Category_CATEGORY_STORAGE,
	"stream":             billingv1.Category_CATEGORY_STORAGE,
	"d1":                 billingv1.Category_CATEGORY_DATABASE,
	"hyperdrive":         billingv1.Category_CATEGORY_DATABASE,
	"argo":               billingv1.Category_CATEGORY_NETWORK,
	"argo smart routing": billingv1.Category_CATEGORY_NETWORK,
	"load balancing":     billingv1.Category_CATEGORY_NETWORK,
	"spectrum":           billingv1.Category_CATEGORY_NETWORK,
}

func categoryOf(product string) billingv1.Category {
	if c, ok := categories[strings.ToLower(product)]; ok {
		return c
	}
	return billingv1.Category_CATEGORY_OTHER
}

// Filter keeps the records that match every condition given. Within one condition, a record matches any of the
// names, without regard to case.
type Filter struct {
	Products, ExcludeProducts []string // Record.Product: ServiceFamilyName
	Services, ExcludeServices []string // ServiceName
	Zones                     []string // ZoneId or ZoneName; a record of no zone never matches
}

// Match reports whether the record is kept.
func (f Filter) Match(r Record) bool {
	has := func(names []string, v string) bool {
		return slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, v) })
	}
	switch {
	case len(f.Products) > 0 && !has(f.Products, r.Product()),
		has(f.ExcludeProducts, r.Product()),
		len(f.Services) > 0 && !has(f.Services, r.Service),
		has(f.ExcludeServices, r.Service),
		len(f.Zones) > 0 && !(r.ZoneID != "" && has(f.Zones, r.ZoneID) || r.ZoneName != "" && has(f.Zones, r.ZoneName)):
		return false
	}
	return true
}

func (s *Service) Fetch(ctx context.Context, req *connect.Request[billingv1.FetchRequest]) (*connect.Response[billingv1.FetchResponse], error) {
	start := time.Now()
	res, err := s.fetch(ctx, req.Msg)
	if err != nil {
		return nil, err
	}
	if res.GetOutcome() == billingv1.Outcome_OUTCOME_OK {
		s.Logger.Info("billing fetch",
			slog.Any("months", req.Msg.GetMonths()), slog.String("outcome", res.GetOutcome().String()),
			slog.Int("lines", len(res.GetLines())), slog.Int("requests", int(res.GetRequests())), slog.Duration("duration", time.Since(start)))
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
	maxRequests := int(req.GetMaxRequests())
	if maxRequests <= 0 {
		return fail(billingv1.Outcome_OUTCOME_REQUEST_CAP, 0, errors.New("max_requests is 0")), nil
	}
	if s.Cloudflare == nil {
		return fail(billingv1.Outcome_OUTCOME_PERMISSION, 0, errors.New("no API token or account: see -api-token-file and -account-id")), nil
	}

	now := s.Now().UTC()
	today := dateOf(now)
	from := months[0]
	until := months[len(months)-1].AddDate(0, 1, -1)
	if today.Before(until) {
		until = today
	}
	if until.Before(from) {
		// Months to come: nothing is used yet.
		return &billingv1.FetchResponse{Outcome: billingv1.Outcome_OUTCOME_OK}, nil
	}

	requests := 0
	errCap := errors.New("more billing cycles than the requests allowed")
	spend := func() bool {
		if requests >= maxRequests {
			return false
		}
		requests++
		return true
	}
	if !spend() {
		return fail(billingv1.Outcome_OUTCOME_REQUEST_CAP, requests, errCap), nil
	}
	covered, subs, err := s.Cloudflare.Subscriptions(ctx)
	if err != nil {
		return fail(outcomeOf(err), requests, err), nil
	}
	if !covered {
		return fail(billingv1.Outcome_OUTCOME_NOT_ENABLED, requests, errors.New("the account's billable usage is not covered: an Enterprise contract account, or no pay-as-you-go subscription")), nil
	}

	sum := newSums(months, s.Filter)
	// The cycles that hold the last day of each month, which close it.
	closing := map[time.Time][]Cycle{}
	// The records of earlier requests: two subscriptions' cycles may overlap, and a request answers every record of the
	// account in its range.
	seen := map[recordKey]bool{}
	for _, sub := range subs {
		subUntil := until
		if !sub.End.IsZero() && dateOf(sub.End).Before(subUntil) {
			subUntil = dateOf(sub.End)
		}
		for _, c := range Cycles(sub.Start, sub.Anchor, from, subUntil) {
			for _, m := range months {
				if last := m.AddDate(0, 1, -1); c.Contains(last) {
					closing[m] = append(closing[m], c)
				}
			}
			if !spend() {
				return fail(billingv1.Outcome_OUTCOME_REQUEST_CAP, requests, errCap), nil
			}
			// to is the first day of the next cycle, or tomorrow during the cycle; a cycle starts on the anchor's
			// day, which the API needs in the range.
			to := c.End.AddDate(0, 0, 1)
			if today.Before(c.End) {
				to = today.AddDate(0, 0, 1)
			}
			records, err := s.Cloudflare.Records(ctx, c.Start, to)
			if err != nil {
				return fail(outcomeOf(err), requests, err), nil
			}
			these := map[recordKey]bool{}
			for _, r := range records {
				k := keyOf(r)
				if seen[k] {
					continue
				}
				these[k] = true
				if err := sum.add(r); err != nil {
					return fail(billingv1.Outcome_OUTCOME_INVALID_RESPONSE, requests, err), nil
				}
			}
			for k := range these {
				seen[k] = true
			}
		}
	}

	final := func(m time.Time) bool {
		// After the next month, whatever the cycles, so that the server gets the month final while it still asks.
		if !now.Before(m.AddDate(0, 2, 0)) {
			return true
		}
		cs := closing[m]
		if len(cs) == 0 {
			return false
		}
		for _, c := range cs {
			if now.Before(c.End.AddDate(0, 0, 1).Add(s.FinalAfter)) {
				return false
			}
		}
		return true
	}
	lines, err := s.lines(sum, final)
	if err != nil {
		return fail(billingv1.Outcome_OUTCOME_INVALID_RESPONSE, requests, err), nil
	}
	return &billingv1.FetchResponse{Outcome: billingv1.Outcome_OUTCOME_OK, Lines: lines, Requests: int32(requests)}, nil
}

// recordKey tells a record apart from the others of its day.
type recordKey struct {
	day                                              time.Time
	subscription, zone, family, service, description string
}

func keyOf(r Record) recordKey {
	return recordKey{r.Day, r.Subscription, r.ZoneID, r.Family, r.Service, r.Description}
}

// sums are the costs of the records of the months, by month and product.
type sums struct {
	months   []time.Time
	filter   Filter
	amounts  map[lineKey]*big.Rat
	through  map[time.Time]time.Time // the last day with data of each month, whatever the filter
	currency string
}

type lineKey struct {
	month   time.Time
	product string
}

func newSums(months []time.Time, f Filter) *sums {
	return &sums{months: months, filter: f, amounts: map[lineKey]*big.Rat{}, through: map[time.Time]time.Time{}}
}

func (s *sums) add(r Record) error {
	month := time.Date(r.Day.Year(), r.Day.Month(), 1, 0, 0, 0, 0, time.UTC)
	if !slices.ContainsFunc(s.months, month.Equal) {
		return nil
	}
	if r.Day.After(s.through[month]) {
		s.through[month] = r.Day
	}
	if !s.filter.Match(r) {
		return nil
	}
	product := r.Product()
	if product == "" {
		return fmt.Errorf("%w: a record of %s without ServiceFamilyName or ServiceName", ErrInvalidResponse, r.Day.Format(time.DateOnly))
	}
	if s.currency != "" && s.currency != r.Currency {
		return fmt.Errorf("%w: records in %s and %s", ErrInvalidResponse, s.currency, r.Currency)
	}
	s.currency = r.Currency
	k := lineKey{month, product}
	if s.amounts[k] == nil {
		s.amounts[k] = new(big.Rat)
	}
	s.amounts[k].Add(s.amounts[k], r.Cost)
	return nil
}

// lines are the sums, one line per month and product.
func (s *Service) lines(sum *sums, final func(time.Time) bool) ([]*billingv1.CostLine, error) {
	lines := make([]*billingv1.CostLine, 0, len(sum.amounts))
	for k, v := range sum.amounts {
		service := k.product + s.ServiceSuffix
		if err := checkName(service, 200); err != nil {
			return nil, fmt.Errorf("%w: service %q: %w", ErrInvalidResponse, service, err)
		}
		f := final(k.month)
		covered := sum.through[k.month]
		if f {
			covered = k.month.AddDate(0, 1, -1)
		}
		lines = append(lines, &billingv1.CostLine{
			Month:        k.month.Format("2006-01"),
			CoveredStart: k.month.Format(time.DateOnly),
			CoveredEnd:   covered.Format(time.DateOnly),
			Service:      service,
			ChargeType:   billingv1.ChargeType_CHARGE_TYPE_USAGE,
			Category:     categoryOf(k.product),
			Amount:       decimal(v),
			Currency:     sum.currency,
			Final:        f,
			Provider:     s.Provider,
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

// checkName fails a name of more than max characters, or with a control character.
func checkName(s string, max int) error {
	if n := utf8.RuneCountInString(s); n > max {
		return fmt.Errorf("%d characters, more than %d", n, max)
	}
	if strings.ContainsFunc(s, unicode.IsControl) {
		return errors.New("a control character")
	}
	return nil
}

// Cycle is a billing cycle: its first and last days, at 00:00 UTC.
type Cycle struct {
	Start, End time.Time
}

// Contains reports whether the day d is one of the cycle's.
func (c Cycle) Contains(d time.Time) bool { return !d.Before(c.Start) && !d.After(c.End) }

// Cycles returns the monthly billing cycles of a subscription that overlap the days [from, until]. The first starts on
// the subscription's start; each other on the day of the month of its billing cycle anchor, or on the last day of a
// month too short for it.
func Cycles(start, anchor, from, until time.Time) []Cycle {
	start, from, until = dateOf(start), dateOf(from), dateOf(until)
	if until.Before(from) {
		return nil
	}
	day := cycleDay(dateOf(start), dateOf(anchor))
	first := func(month time.Time) time.Time {
		return time.Date(month.Year(), month.Month(), min(day, daysIn(month)), 0, 0, 0, 0, time.UTC)
	}
	var out []Cycle
	month := time.Date(from.Year(), from.Month()-1, 1, 0, 0, 0, 0, time.UTC)
	for ; !first(month).After(until); month = month.AddDate(0, 1, 0) {
		c := Cycle{Start: first(month), End: first(month.AddDate(0, 1, 0)).AddDate(0, 0, -1)}
		if c.End.Before(start) || c.End.Before(from) {
			continue
		}
		if c.Start.Before(start) {
			c.Start = start
		}
		out = append(out, c)
	}
	return out
}

// cycleDay is the day of the month the cycles start on. An anchor on the last day of a short month stands for a later
// day: a subscription started on January 31 renews on February 28, then on March 31.
func cycleDay(start, anchor time.Time) int {
	d := anchor.Day()
	if d == daysIn(anchor) && start.Day() > d {
		return start.Day()
	}
	return d
}

// daysIn returns the number of days of t's month.
func daysIn(t time.Time) int {
	return time.Date(t.Year(), t.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()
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

// outcomeOf maps an error of a call to Cloudflare to the outcome the server acts on.
func outcomeOf(err error) billingv1.Outcome {
	if errors.Is(err, ErrInvalidResponse) {
		return billingv1.Outcome_OUTCOME_INVALID_RESPONSE
	}
	status := 0
	var apiErr *cloudflare.Error
	var statusErr *StatusError
	switch {
	case errors.As(err, &apiErr):
		// An invalid token is a 400 with code 9106.
		if slices.ContainsFunc(apiErr.Errors, func(e cloudflare.ErrorData) bool { return e.Code == codeInvalidToken }) {
			return billingv1.Outcome_OUTCOME_PERMISSION
		}
		status = apiErr.StatusCode
	case errors.As(err, &statusErr):
		// An answer whose body is not Cloudflare's error, such as the HTML of a proxy.
		status = statusErr.Status
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		// The token lacks Billing Read, or the account is not one it may read: Cloudflare answers both with 403 and
		// code 10000.
		return billingv1.Outcome_OUTCOME_PERMISSION
	case status == http.StatusNotFound:
		return billingv1.Outcome_OUTCOME_NOT_FOUND
	case status == http.StatusTooManyRequests:
		return billingv1.Outcome_OUTCOME_THROTTLED
	case status >= 500:
		return billingv1.Outcome_OUTCOME_UNAVAILABLE
	case status != 0:
		return billingv1.Outcome_OUTCOME_INVALID_RESPONSE
	}
	var urlErr *url.Error
	var netErr net.Error
	if errors.As(err, &urlErr) || errors.As(err, &netErr) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		// A network error, a timeout, or the end of the call.
		return billingv1.Outcome_OUTCOME_UNAVAILABLE
	}
	// The SDK could not read the answer.
	return billingv1.Outcome_OUTCOME_INVALID_RESPONSE
}

// decimal writes r, a sum of decimals, exactly: its denominator divides a power of ten.
func decimal(r *big.Rat) string {
	p := big.NewInt(1)
	ten := big.NewInt(10)
	for n := 0; n <= 100; n++ {
		if new(big.Int).Mod(p, r.Denom()).Sign() == 0 {
			return r.FloatString(n)
		}
		p.Mul(p, ten)
	}
	return r.FloatString(100)
}
