package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect"

	billingv1 "github.com/mycroblog/plugin/gen/my/plugin/billing/v1"
	"github.com/mycroblog/plugin/gen/my/plugin/billing/v1/billingv1connect"
)

// DefaultProvider is the provider of the lines unless -provider says another.
const DefaultProvider = "Google Cloud"

// pacific is the time zone of the invoice months of Cloud Billing, and of the periods of its budgets.
const pacific = "America/Los_Angeles"

// closingDay is the day of the next month, in Pacific time, from which a month is final. Google Cloud marks no month as
// closed, so the plugin follows the rule of the server's adapter (billing_sources = gcp).
const closingDay = 5

// Limits of the protocol on a line.
const (
	maxServiceLen  = 200
	maxProviderLen = 100
)

// A Source reads the costs of the months, each the first day of an invoice month (a date at 00:00 UTC). today is the
// date in Pacific time. It makes at most maxRequests billed calls, and returns how many it made, and the bytes they
// billed, even with an error.
type Source interface {
	Fetch(ctx context.Context, months []time.Time, today time.Time, maxRequests int) (Result, error)
}

// Result is what a Source read.
type Result struct {
	Lines       []Line
	Requests    int
	BytesBilled int64
}

// Line is the cost of a month, service, and charge type, before the provider and the suffix are given.
type Line struct {
	Month   time.Time
	Service string
	Charge  billingv1.ChargeType
	// Amount is a decimal, such as "-1.75".
	Amount   string
	Currency string
	// Through is the last day with data of a month that is not final.
	Through time.Time
	// Category, if not CATEGORY_UNSPECIFIED, is the line's; else the service's.
	Category billingv1.Category
}

// Service implements BillingService.Fetch with a Source of Google Cloud.
type Service struct {
	// Connect makes the Source on the first billed fetch; an error, such as missing credentials, answers
	// OUTCOME_PERMISSION, and the next fetch tries again. Nil when the plugin is not configured.
	Connect func(context.Context) (Source, error)
	// Provider names the provider of every line, and ServiceSuffix is appended to every service.
	Provider      string
	ServiceSuffix string
	// MaxRequests, if not 0, caps the billed calls of a fetch below the server's max_requests.
	MaxRequests int
	Location    *time.Location
	Now         func() time.Time
	Logger      *slog.Logger

	mu     sync.Mutex
	source Source
}

// NewHandler returns the path and the handler of BillingService.
func NewHandler(s *Service, opts ...connect.HandlerOption) (string, http.Handler) {
	return billingv1connect.NewBillingServiceHandler(s, opts...)
}

func (s *Service) Fetch(ctx context.Context, req *connect.Request[billingv1.FetchRequest]) (*connect.Response[billingv1.FetchResponse], error) {
	start := time.Now()
	res, err := s.fetch(ctx, req.Msg)
	if err != nil {
		return nil, err
	}
	if res.GetOutcome() == billingv1.Outcome_OUTCOME_OK {
		s.Logger.Info("billing fetch", slog.Any("months", req.Msg.GetMonths()), slog.String("outcome", res.GetOutcome().String()),
			slog.Int("lines", len(res.GetLines())), slog.Int("requests", int(res.GetRequests())), slog.Int64("bytes_billed", res.GetBytesBilled()),
			slog.Duration("duration", time.Since(start)))
	}
	return connect.NewResponse(res), nil
}

func (s *Service) fetch(ctx context.Context, req *billingv1.FetchRequest) (*billingv1.FetchResponse, error) {
	months, err := parseMonths(req.GetMonths())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	fail := func(o billingv1.Outcome, res Result, why error) *billingv1.FetchResponse {
		s.Logger.Warn("billing fetch failed", slog.Any("months", req.GetMonths()), slog.String("outcome", o.String()),
			slog.Int("requests", res.Requests), slog.Int64("bytes_billed", res.BytesBilled), slog.Any("error", why))
		return &billingv1.FetchResponse{Outcome: o, Requests: int32(res.Requests), BytesBilled: res.BytesBilled}
	}
	maxRequests := int(req.GetMaxRequests())
	if maxRequests <= 0 {
		return fail(billingv1.Outcome_OUTCOME_REQUEST_CAP, Result{}, errors.New("max_requests is 0")), nil
	}
	if s.MaxRequests > 0 && s.MaxRequests < maxRequests {
		maxRequests = s.MaxRequests
	}
	src, err := s.connect(ctx)
	if err != nil {
		return fail(billingv1.Outcome_OUTCOME_PERMISSION, Result{}, err), nil
	}

	today := dateOf(s.Now(), s.Location)
	var begun []time.Time
	for _, m := range months {
		if !today.Before(m) {
			begun = append(begun, m)
		}
	}
	if len(begun) == 0 {
		// Months to come: nothing is used yet.
		return &billingv1.FetchResponse{Outcome: billingv1.Outcome_OUTCOME_OK}, nil
	}

	res, err := src.Fetch(ctx, begun, today, maxRequests)
	if err != nil {
		return fail(outcomeOf(err), res, err), nil
	}
	lines, err := s.lines(res.Lines, begun, today)
	if err != nil {
		return fail(billingv1.Outcome_OUTCOME_INVALID_RESPONSE, res, err), nil
	}
	return &billingv1.FetchResponse{Outcome: billingv1.Outcome_OUTCOME_OK, Lines: lines, Requests: int32(res.Requests), BytesBilled: res.BytesBilled}, nil
}

// connect returns the Source, making it on the first call that succeeds.
func (s *Service) connect(ctx context.Context) (Source, error) {
	if s.Connect == nil {
		return nil, errors.New("not configured: see -table, or -method budget and -budget-subscription")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.source != nil {
		return s.source, nil
	}
	src, err := s.Connect(ctx)
	if err != nil {
		return nil, fmt.Errorf("the client of Google Cloud, with Application Default Credentials: %w", err)
	}
	s.source = src
	return src, nil
}

// lines gives the lines of a Source their provider, service, category, and covered range.
func (s *Service) lines(in []Line, months []time.Time, today time.Time) ([]*billingv1.CostLine, error) {
	type key struct {
		month   string
		service string
		charge  billingv1.ChargeType
	}
	seen := map[key]bool{}
	out := make([]*billingv1.CostLine, 0, len(in))
	for _, l := range in {
		if !slices.ContainsFunc(months, l.Month.Equal) {
			return nil, fmt.Errorf("a line of %s, which was not asked for", l.Month.Format("2006-01"))
		}
		service := l.Service + s.ServiceSuffix
		if err := checkName(service, maxServiceLen); err != nil {
			return nil, fmt.Errorf("service %q: %w", service, err)
		}
		k := key{l.Month.Format("2006-01"), service, l.Charge}
		if seen[k] {
			return nil, fmt.Errorf("two lines of %s, %s, %s", k.month, service, l.Charge)
		}
		seen[k] = true
		final := closed(l.Month, today)
		end := l.Month.AddDate(0, 1, -1)
		if !final {
			end = l.Through
		}
		out = append(out, &billingv1.CostLine{
			Month:        k.month,
			CoveredStart: l.Month.Format(time.DateOnly),
			CoveredEnd:   end.Format(time.DateOnly),
			Service:      service,
			ChargeType:   l.Charge,
			Category:     cmp.Or(l.Category, categoryOf(l.Service, l.Charge)),
			Amount:       l.Amount,
			Currency:     l.Currency,
			Final:        final,
			Provider:     s.Provider,
		})
	}
	slices.SortFunc(out, func(a, b *billingv1.CostLine) int {
		return cmp.Or(strings.Compare(a.Month, b.Month), strings.Compare(a.Service, b.Service), cmp.Compare(a.ChargeType, b.ChargeType))
	})
	return out, nil
}

// checkName accepts a name of at most limit characters, without control characters.
func checkName(v string, limit int) error {
	if !utf8.ValidString(v) || utf8.RuneCountInString(v) > limit || strings.IndexFunc(v, unicode.IsControl) >= 0 {
		return fmt.Errorf("more than %d characters, or a control character", limit)
	}
	return nil
}

// parseMonths returns the first day of each month (00:00 UTC): one or two, YYYY-MM, oldest first.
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

// dateOf returns the date of t in loc, as 00:00 UTC of that date.
func dateOf(t time.Time, loc *time.Location) time.Time {
	y, m, d := t.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// closed reports whether the month is final on today: from the closingDay of the next month on.
func closed(month, today time.Time) bool {
	return !today.Before(month.AddDate(0, 1, closingDay-1))
}

// through clamps the last day with data of an open month to the month, and to today.
func through(month, last, today time.Time) time.Time {
	end := month.AddDate(0, 1, -1)
	if today.Before(end) {
		end = today
	}
	switch {
	case last.IsZero() || last.After(end):
		return end
	case last.Before(month):
		return month
	}
	return last
}

// outcomeError is an error of Google Cloud with the outcome it maps to.
type outcomeError struct {
	outcome billingv1.Outcome
	err     error
}

func (e *outcomeError) Error() string { return e.err.Error() }
func (e *outcomeError) Unwrap() error { return e.err }

// failure wraps err in its outcome.
func failure(o billingv1.Outcome, err error) error { return &outcomeError{o, err} }

// invalid is an answer of Google Cloud that is not usable.
func invalid(format string, args ...any) error {
	return failure(billingv1.Outcome_OUTCOME_INVALID_RESPONSE, fmt.Errorf(format, args...))
}

// errRequestCap says that the calls left need more requests than allowed.
func errRequestCap(made int) error {
	return failure(billingv1.Outcome_OUTCOME_REQUEST_CAP, fmt.Errorf("%d calls made, and more are needed", made))
}

// outcomeOf maps an error to the outcome the server acts on: a network error, a timeout, or the end of the call is
// OUTCOME_UNAVAILABLE.
func outcomeOf(err error) billingv1.Outcome {
	var oe *outcomeError
	if errors.As(err, &oe) {
		return oe.outcome
	}
	return billingv1.Outcome_OUTCOME_UNAVAILABLE
}

// The categories of the services of Google Cloud, by their service.description; the others are CATEGORY_OTHER. The
// same table as the server's adapter.
var categories = map[string]billingv1.Category{
	"Compute Engine":                     billingv1.Category_CATEGORY_COMPUTE,
	"Cloud Run":                          billingv1.Category_CATEGORY_COMPUTE,
	"Cloud Run Functions":                billingv1.Category_CATEGORY_COMPUTE,
	"Cloud Functions":                    billingv1.Category_CATEGORY_COMPUTE,
	"Kubernetes Engine":                  billingv1.Category_CATEGORY_COMPUTE,
	"App Engine":                         billingv1.Category_CATEGORY_COMPUTE,
	"Cloud Tasks":                        billingv1.Category_CATEGORY_COMPUTE,
	"Cloud Scheduler":                    billingv1.Category_CATEGORY_COMPUTE,
	"Cloud Pub/Sub":                      billingv1.Category_CATEGORY_COMPUTE,
	"Cloud Build":                        billingv1.Category_CATEGORY_COMPUTE,
	"Cloud SQL":                          billingv1.Category_CATEGORY_DATABASE,
	"AlloyDB":                            billingv1.Category_CATEGORY_DATABASE,
	"Cloud Spanner":                      billingv1.Category_CATEGORY_DATABASE,
	"Cloud Firestore":                    billingv1.Category_CATEGORY_DATABASE,
	"Cloud Memorystore for Redis":        billingv1.Category_CATEGORY_DATABASE,
	"Memorystore for Valkey":             billingv1.Category_CATEGORY_DATABASE,
	"Cloud Storage":                      billingv1.Category_CATEGORY_STORAGE,
	"Artifact Registry":                  billingv1.Category_CATEGORY_STORAGE,
	"Cloud Filestore":                    billingv1.Category_CATEGORY_STORAGE,
	"Networking":                         billingv1.Category_CATEGORY_NETWORK,
	"Cloud CDN":                          billingv1.Category_CATEGORY_NETWORK,
	"Cloud Load Balancing":               billingv1.Category_CATEGORY_NETWORK,
	"Cloud DNS":                          billingv1.Category_CATEGORY_DOMAIN,
	"Cloud Domains":                      billingv1.Category_CATEGORY_DOMAIN,
	"Secret Manager":                     billingv1.Category_CATEGORY_SOFTWARE,
	"Cloud Key Management Service (KMS)": billingv1.Category_CATEGORY_SOFTWARE,
	"Cloud Logging":                      billingv1.Category_CATEGORY_SOFTWARE,
	"Cloud Monitoring":                   billingv1.Category_CATEGORY_SOFTWARE,
	"Cloud Trace":                        billingv1.Category_CATEGORY_SOFTWARE,
}

// categoryOf returns the category of a service and charge type: CATEGORY_OTHER for an unknown service and for taxes.
func categoryOf(service string, charge billingv1.ChargeType) billingv1.Category {
	if c, ok := categories[service]; ok && charge != billingv1.ChargeType_CHARGE_TYPE_TAX {
		return c
	}
	return billingv1.Category_CATEGORY_OTHER
}

// chargeOf maps a cost_type of the export (regular, tax, adjustment, rounding error) to its charge type.
func chargeOf(costType string) billingv1.ChargeType {
	switch strings.ToLower(strings.TrimSpace(costType)) {
	case "regular", "":
		return billingv1.ChargeType_CHARGE_TYPE_USAGE
	case "tax":
		return billingv1.ChargeType_CHARGE_TYPE_TAX
	case "adjustment", "rounding error":
		return billingv1.ChargeType_CHARGE_TYPE_ADJUSTMENT
	}
	return billingv1.ChargeType_CHARGE_TYPE_OTHER
}
