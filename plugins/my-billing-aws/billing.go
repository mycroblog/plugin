package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/costexplorer"
	cetypes "github.com/aws/aws-sdk-go-v2/service/costexplorer/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	billingv1 "github.com/mycroblog/plugin/gen/my/plugin/billing/v1"
	"github.com/mycroblog/plugin/gen/my/plugin/billing/v1/billingv1connect"
)

// CostExplorer is the call of Cost Explorer that the plugin makes; *costexplorer.Client is one.
type CostExplorer interface {
	GetCostAndUsage(ctx context.Context, in *costexplorer.GetCostAndUsageInput, optFns ...func(*costexplorer.Options)) (*costexplorer.GetCostAndUsageOutput, error)
}

// Service implements BillingService.Fetch with GetCostAndUsage of Cost Explorer.
type Service struct {
	// CE is nil when the plugin has no AWS configuration: every billed call then answers OUTCOME_PERMISSION.
	CE CostExplorer
	// Credentials, if not nil, are retrieved before a request is set aside, so that missing or refused credentials
	// cost no request.
	Credentials aws.CredentialsProvider
	Caps        *Caps
	Metric      string
	Filter      *cetypes.Expression
	BillingView string
	Exclude     Exclusions
	// Provider names the provider of every line; ServiceSuffix is appended to every service.
	Provider      string
	ServiceSuffix string
	// Timeout bounds each request.
	Timeout time.Duration
	Now     func() time.Time
	Logger  *slog.Logger
}

// NewHandler returns the path and the handler of BillingService.
func NewHandler(s *Service, opts ...connect.HandlerOption) (string, http.Handler) {
	return billingv1connect.NewBillingServiceHandler(s, opts...)
}

// DefaultProvider is the provider of the lines without -provider.
const DefaultProvider = "AWS"

// DefaultMetric is the metric closest to the invoice: the cost after the discounts.
const DefaultMetric = "NetUnblendedCost"

// metrics are the metrics of -metric: those of GetCostAndUsage in money. UsageQuantity and NormalizedUsageAmount are
// not money, and EstimatedContractedCost goes only with a filter on an AI usage type group.
var metrics = []string{
	"NetUnblendedCost", "UnblendedCost", "NetAmortizedCost", "AmortizedCost", "BlendedCost",
	"BilledCost", "ContractedCost", "ListCost", "PublicEquivalentBilledCost", "PublicOnDemandCost",
}

// analyticsMetrics are the cost analytics metrics, which have values from November 2026 on.
var analyticsMetrics = []string{"BilledCost", "ContractedCost", "ListCost", "PublicEquivalentBilledCost", "PublicOnDemandCost"}

// analyticsSince is the first month of the cost analytics metrics.
var analyticsSince = time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC)

// CheckMetric accepts the metrics of -metric.
func CheckMetric(m string) error {
	if !slices.Contains(metrics, m) {
		return fmt.Errorf("unknown metric %q; want one of %s", m, strings.Join(metrics, ", "))
	}
	return nil
}

// billingViewARNRe is the pattern of BillingViewArn in GetCostAndUsage's API reference.
var billingViewARNRe = regexp.MustCompile(`^arn:aws[a-z-]*:(billing)::[0-9]{12}:billingview/[-a-zA-Z0-9/:_+=.-@]{1,43}$`)

// CheckBillingViewARN accepts the ARN of a billing view, arn:aws:billing::123456789012:billingview/primary.
func CheckBillingViewARN(v string) error {
	if len(v) < 20 || len(v) > 2048 || !billingViewARNRe.MatchString(v) {
		return fmt.Errorf("%q is not the ARN of a billing view, such as arn:aws:billing::123456789012:billingview/custom-1a2b3c4d", v)
	}
	return nil
}

// CheckProvider accepts a provider of the protocol: at most 100 characters on one line.
func CheckProvider(v string) error {
	if strings.TrimSpace(v) == "" || utf8.RuneCountInString(v) > 100 || strings.ContainsFunc(v, unicode.IsControl) || !utf8.ValidString(v) {
		return fmt.Errorf("provider %q: want 1 to 100 characters, without control characters", v)
	}
	return nil
}

// CheckServiceSuffix accepts a suffix of the services, which leaves room for the names of Cost Explorer.
func CheckServiceSuffix(v string) error {
	if utf8.RuneCountInString(v) > 50 || strings.ContainsFunc(v, unicode.IsControl) || !utf8.ValidString(v) {
		return fmt.Errorf("service suffix %q: want at most 50 characters, without control characters", v)
	}
	return nil
}

func (s *Service) Fetch(ctx context.Context, req *connect.Request[billingv1.FetchRequest]) (*connect.Response[billingv1.FetchResponse], error) {
	start := time.Now()
	res, err := s.fetch(ctx, req.Msg)
	if err != nil {
		return nil, err
	}
	if res.GetOutcome() == billingv1.Outcome_OUTCOME_OK {
		s.Logger.Info("billing fetch", slog.Any("months", req.Msg.GetMonths()), slog.String("outcome", res.GetOutcome().String()),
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
	if req.GetMaxRequests() <= 0 {
		return fail(billingv1.Outcome_OUTCOME_REQUEST_CAP, 0, errors.New("max_requests is 0")), nil
	}
	if s.CE == nil {
		return fail(billingv1.Outcome_OUTCOME_PERMISSION, 0, errors.New("no AWS configuration: see the plugin's log at its start")), nil
	}

	now := s.Now().UTC()
	today := now.Truncate(24 * time.Hour)
	from := months[0]
	to := months[len(months)-1].AddDate(0, 1, 0)
	if tomorrow := today.AddDate(0, 0, 1); tomorrow.Before(to) {
		to = tomorrow
	}
	if !to.After(from) {
		// Months to come: nothing is used yet.
		return &billingv1.FetchResponse{Outcome: billingv1.Outcome_OUTCOME_OK}, nil
	}
	if slices.Contains(analyticsMetrics, s.Metric) && from.Before(analyticsSince) {
		return fail(billingv1.Outcome_OUTCOME_NOT_FOUND, 0, fmt.Errorf("%s has values from %s on, and %s is earlier", s.Metric, analyticsSince.Format("2006-01"), from.Format("2006-01"))), nil
	}

	if s.Credentials != nil {
		cctx, cancel := s.withTimeout(ctx)
		_, err := s.Credentials.Retrieve(cctx)
		cancel()
		if err != nil {
			return fail(credentialsOutcome(ctx, err), 0, fmt.Errorf("credentials: %w", err)), nil
		}
	}

	in := &costexplorer.GetCostAndUsageInput{
		TimePeriod:  &cetypes.DateInterval{Start: aws.String(from.Format(time.DateOnly)), End: aws.String(to.Format(time.DateOnly))},
		Granularity: cetypes.GranularityMonthly,
		Metrics:     []string{s.Metric},
		GroupBy: []cetypes.GroupDefinition{
			{Type: cetypes.GroupDefinitionTypeDimension, Key: aws.String(string(cetypes.DimensionService))},
			{Type: cetypes.GroupDefinitionTypeDimension, Key: aws.String(string(cetypes.DimensionRecordType))},
		},
		Filter: s.Filter,
	}
	if s.BillingView != "" {
		in.BillingViewArn = aws.String(s.BillingView)
	}
	acc := newAccumulator(months, s.Metric, s.Exclude)
	requests := 0
	for {
		if requests >= int(req.GetMaxRequests()) {
			return fail(billingv1.Outcome_OUTCOME_REQUEST_CAP, requests, fmt.Errorf("%d pages taken, more remain, and max_requests is %d", requests, req.GetMaxRequests())), nil
		}
		if err := s.Caps.Reserve(s.Now()); err != nil {
			o := billingv1.Outcome_OUTCOME_REQUEST_CAP
			if !errors.Is(err, ErrCapReached) {
				// The state file cannot be written, so the request would not count: none is sent.
				o = billingv1.Outcome_OUTCOME_UNAVAILABLE
			}
			return fail(o, requests, err), nil
		}
		requests++
		cctx, cancel := s.withTimeout(ctx)
		out, err := s.CE.GetCostAndUsage(cctx, in)
		cancel()
		if err != nil {
			return fail(outcomeOf(ctx, err), requests, err), nil
		}
		for _, r := range out.ResultsByTime {
			if err := acc.add(r); err != nil {
				return fail(billingv1.Outcome_OUTCOME_INVALID_RESPONSE, requests, err), nil
			}
		}
		if aws.ToString(out.NextPageToken) == "" {
			break
		}
		in.NextPageToken = out.NextPageToken
	}
	lines, err := acc.lines(today, s.Provider, s.ServiceSuffix)
	if err != nil {
		return fail(billingv1.Outcome_OUTCOME_INVALID_RESPONSE, requests, err), nil
	}
	return &billingv1.FetchResponse{Outcome: billingv1.Outcome_OUTCOME_OK, Lines: lines, Requests: int32(requests)}, nil
}

func (s *Service) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if s.Timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, s.Timeout)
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

// The error codes of AWS, beside the modeled exceptions of GetCostAndUsage, by outcome: the common errors of the API
// reference, and those of the credentials (STS) and of the signature.
var (
	permissionCodes = []string{
		"AccessDeniedException", "AccessDenied", "NotAuthorized", "UnrecognizedClientException", "InvalidClientTokenId",
		"ExpiredTokenException", "ExpiredToken", "SignatureDoesNotMatch", "InvalidSignatureException",
		"MissingAuthenticationToken", "IncompleteSignature", "InvalidIdentityToken", "IDPRejectedClaim",
		"RegionDisabledException",
	}
	throttledCodes   = []string{"ThrottlingException", "Throttling", "TooManyRequestsException", "IDPCommunicationError"}
	notEnabledCodes  = []string{"OptInRequired"}
	unavailableCodes = []string{"InternalFailure", "ServiceUnavailable", "ServiceUnavailableException", "RequestTimeoutException"}
)

// outcomeOf maps an error of GetCostAndUsage to the outcome the server acts on.
func outcomeOf(ctx context.Context, err error) billingv1.Outcome {
	if ctx.Err() != nil {
		// The server's call ended: it will not read the answer, and retries a transport error.
		return billingv1.Outcome_OUTCOME_UNAVAILABLE
	}
	var (
		unavailable *cetypes.DataUnavailableException
		limit       *cetypes.LimitExceededException
		expired     *cetypes.BillExpirationException
		viewHealth  *cetypes.BillingViewHealthStatusException
		notFound    *cetypes.ResourceNotFoundException
		badToken    *cetypes.InvalidNextTokenException
		changed     *cetypes.RequestChangedException
	)
	switch {
	case errors.As(err, &unavailable):
		// Cost Explorer is not enabled for the account, or Linked Account Access is off.
		return billingv1.Outcome_OUTCOME_NOT_ENABLED
	case errors.As(err, &limit):
		return billingv1.Outcome_OUTCOME_THROTTLED
	case errors.As(err, &expired), errors.As(err, &notFound):
		// The bill of the period expired, or the billing view does not exist.
		return billingv1.Outcome_OUTCOME_NOT_FOUND
	case errors.As(err, &viewHealth):
		// The billing view is not HEALTHY: its data is not there to read, which retrying soon does not fix.
		return billingv1.Outcome_OUTCOME_NOT_ENABLED
	case errors.As(err, &badToken), errors.As(err, &changed):
		return billingv1.Outcome_OUTCOME_INVALID_RESPONSE
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		if o, ok := outcomeOfCode(apiErr.ErrorCode()); ok {
			return o
		}
		if apiErr.ErrorFault() == smithy.FaultServer || serverError(err) {
			return billingv1.Outcome_OUTCOME_UNAVAILABLE
		}
		// Such as a ValidationException: the request is wrong, which retrying does not fix.
		return billingv1.Outcome_OUTCOME_INVALID_RESPONSE
	}
	var send *smithyhttp.RequestSendError
	var netErr net.Error
	if serverError(err) || errors.As(err, &send) || errors.As(err, &netErr) {
		// A 5xx, or no answer: the SDK reports a failed send as a ResponseError of status 0.
		return billingv1.Outcome_OUTCOME_UNAVAILABLE
	}
	var resp *smithyhttp.ResponseError
	var deser *smithy.DeserializationError
	if errors.As(err, &resp) || errors.As(err, &deser) {
		// An answer that is neither a result nor an error of the API.
		return billingv1.Outcome_OUTCOME_INVALID_RESPONSE
	}
	// A network error or a timeout.
	return billingv1.Outcome_OUTCOME_UNAVAILABLE
}

func outcomeOfCode(code string) (billingv1.Outcome, bool) {
	switch {
	case slices.Contains(permissionCodes, code):
		return billingv1.Outcome_OUTCOME_PERMISSION, true
	case slices.Contains(throttledCodes, code):
		return billingv1.Outcome_OUTCOME_THROTTLED, true
	case slices.Contains(notEnabledCodes, code):
		return billingv1.Outcome_OUTCOME_NOT_ENABLED, true
	case slices.Contains(unavailableCodes, code):
		return billingv1.Outcome_OUTCOME_UNAVAILABLE, true
	}
	return 0, false
}

// credentialsOutcome maps an error of retrieving the credentials. STS's answers map as those of Cost Explorer; with no
// answer of AWS, the credentials are missing (the default chain found none) or cannot be had, which is a permission
// failure: retrying soon does not fix it.
func credentialsOutcome(ctx context.Context, err error) billingv1.Outcome {
	if ctx.Err() != nil {
		return billingv1.Outcome_OUTCOME_UNAVAILABLE
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		if o, ok := outcomeOfCode(apiErr.ErrorCode()); ok {
			return o
		}
		if apiErr.ErrorFault() == smithy.FaultServer || serverError(err) {
			return billingv1.Outcome_OUTCOME_UNAVAILABLE
		}
		return billingv1.Outcome_OUTCOME_PERMISSION
	}
	if serverError(err) {
		return billingv1.Outcome_OUTCOME_UNAVAILABLE
	}
	var netErr net.Error
	if errors.As(err, &netErr) && isSTS(err) {
		// STS did not answer.
		return billingv1.Outcome_OUTCOME_UNAVAILABLE
	}
	return billingv1.Outcome_OUTCOME_PERMISSION
}

// isSTS reports whether err comes from a call to STS, rather than from the sources of the default chain.
func isSTS(err error) bool {
	var op *smithy.OperationError
	return errors.As(err, &op) && op.Service() == "STS"
}

// serverError reports whether err comes from an HTTP response of status 5xx.
func serverError(err error) bool {
	var resp *smithyhttp.ResponseError
	return errors.As(err, &resp) && resp.HTTPStatusCode() >= 500
}

// chargeTypeOf maps a RECORD_TYPE of Cost Explorer to its charge type.
func chargeTypeOf(recordType string) billingv1.ChargeType {
	switch strings.ToLower(strings.TrimSpace(recordType)) {
	case "usage", "discountedusage", "savingsplancoveredusage":
		return billingv1.ChargeType_CHARGE_TYPE_USAGE
	case "credit":
		return billingv1.ChargeType_CHARGE_TYPE_CREDIT
	case "refund":
		return billingv1.ChargeType_CHARGE_TYPE_REFUND
	case "tax":
		return billingv1.ChargeType_CHARGE_TYPE_TAX
	case "support", "support fee":
		return billingv1.ChargeType_CHARGE_TYPE_SUPPORT
	case "rifee", "fee", "recurring reservation fee", "upfront reservation fee", "savingsplanrecurringfee", "savingsplanupfrontfee":
		return billingv1.ChargeType_CHARGE_TYPE_FEE
	}
	return billingv1.ChargeType_CHARGE_TYPE_OTHER
}

// categories are those of the known services of the SERVICE dimension; the others are CATEGORY_OTHER.
var categories = map[string]billingv1.Category{
	"Amazon Elastic Compute Cloud - Compute":          billingv1.Category_CATEGORY_COMPUTE,
	"EC2 - Other":                                     billingv1.Category_CATEGORY_COMPUTE,
	"AWS Lambda":                                      billingv1.Category_CATEGORY_COMPUTE,
	"Amazon Elastic Container Service":                billingv1.Category_CATEGORY_COMPUTE,
	"Amazon Elastic Container Service for Kubernetes": billingv1.Category_CATEGORY_COMPUTE,
	"AWS Fargate":                                     billingv1.Category_CATEGORY_COMPUTE,
	"AWS App Runner":                                  billingv1.Category_CATEGORY_COMPUTE,
	"Amazon Lightsail":                                billingv1.Category_CATEGORY_COMPUTE,
	"Amazon Simple Queue Service":                     billingv1.Category_CATEGORY_COMPUTE,
	"Amazon Simple Notification Service":              billingv1.Category_CATEGORY_COMPUTE,
	"AWS Key Management Service":                      billingv1.Category_CATEGORY_SOFTWARE,
	"AWS Secrets Manager":                             billingv1.Category_CATEGORY_SOFTWARE,
	"AmazonCloudWatch":                                billingv1.Category_CATEGORY_SOFTWARE,
	"AWS X-Ray":                                       billingv1.Category_CATEGORY_SOFTWARE,
	"Amazon Relational Database Service":              billingv1.Category_CATEGORY_DATABASE,
	"Amazon Aurora DSQL":                              billingv1.Category_CATEGORY_DATABASE,
	"Amazon DynamoDB":                                 billingv1.Category_CATEGORY_DATABASE,
	"Amazon ElastiCache":                              billingv1.Category_CATEGORY_DATABASE,
	"Amazon MemoryDB":                                 billingv1.Category_CATEGORY_DATABASE,
	"Amazon Simple Storage Service":                   billingv1.Category_CATEGORY_STORAGE,
	"Amazon Elastic File System":                      billingv1.Category_CATEGORY_STORAGE,
	"Amazon Elastic Block Store":                      billingv1.Category_CATEGORY_STORAGE,
	"Amazon EC2 Container Registry (ECR)":             billingv1.Category_CATEGORY_STORAGE,
	"AWS Backup":                                      billingv1.Category_CATEGORY_STORAGE,
	"Amazon CloudFront":                               billingv1.Category_CATEGORY_NETWORK,
	"Amazon Virtual Private Cloud":                    billingv1.Category_CATEGORY_NETWORK,
	"Elastic Load Balancing":                          billingv1.Category_CATEGORY_NETWORK,
	"Amazon API Gateway":                              billingv1.Category_CATEGORY_NETWORK,
	"AWS Data Transfer":                               billingv1.Category_CATEGORY_NETWORK,
	"AWS WAF":                                         billingv1.Category_CATEGORY_NETWORK,
	"Amazon Route 53":                                 billingv1.Category_CATEGORY_DOMAIN,
	"Amazon Registrar":                                billingv1.Category_CATEGORY_DOMAIN,
	"Amazon Simple Email Service":                     billingv1.Category_CATEGORY_EMAIL,
}

// categoryOf returns the category of a service's charge: that of the service, but for taxes, which are other.
func categoryOf(service string, charge billingv1.ChargeType) billingv1.Category {
	if c, ok := categories[service]; ok && charge != billingv1.ChargeType_CHARGE_TYPE_TAX {
		return c
	}
	return billingv1.Category_CATEGORY_OTHER
}

// decimalRe is an amount of Cost Explorer: a plain decimal.
var decimalRe = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)

// currencyRe is an ISO 4217 code.
var currencyRe = regexp.MustCompile(`^[A-Z]{3}$`)

// accumulator sums the groups of the pages by month, service, and charge type: several record types make one charge
// type, and a group may come in more than one page.
type accumulator struct {
	months  []time.Time
	metric  string
	exclude Exclusions
	sums    map[lineKey]*lineSum
	final   map[time.Time]bool
}

type lineKey struct {
	month   time.Time
	service string
	charge  billingv1.ChargeType
}

type lineSum struct {
	amount   *big.Rat
	raw      string // the amount as answered, while one group makes the line
	groups   int
	scale    int
	currency string
}

func newAccumulator(months []time.Time, metric string, exclude Exclusions) *accumulator {
	return &accumulator{months: months, metric: metric, exclude: exclude, sums: map[lineKey]*lineSum{}, final: map[time.Time]bool{}}
}

func (a *accumulator) add(r cetypes.ResultByTime) error {
	if r.TimePeriod == nil {
		return errors.New("a result without a time period")
	}
	start, err := time.Parse(time.DateOnly, aws.ToString(r.TimePeriod.Start))
	if err != nil {
		return fmt.Errorf("time period start %q", aws.ToString(r.TimePeriod.Start))
	}
	if start.Day() != 1 {
		return fmt.Errorf("time period %s does not start a month", start.Format(time.DateOnly))
	}
	if !slices.Contains(a.months, start) {
		return nil
	}
	a.final[start] = !r.Estimated
	for _, g := range r.Groups {
		if len(g.Keys) != 2 || strings.TrimSpace(g.Keys[0]) == "" {
			return fmt.Errorf("group keys %q, want SERVICE and RECORD_TYPE", g.Keys)
		}
		service, recordType := g.Keys[0], g.Keys[1]
		if a.exclude.excludes(service, recordType) {
			continue
		}
		m, ok := g.Metrics[a.metric]
		if !ok || m.Amount == nil {
			return fmt.Errorf("group %q has no %s", g.Keys, a.metric)
		}
		raw := aws.ToString(m.Amount)
		if !decimalRe.MatchString(raw) {
			return fmt.Errorf("group %q: amount %q", g.Keys, raw)
		}
		amount, _ := new(big.Rat).SetString(raw)
		currency := aws.ToString(m.Unit)
		if currency == "" {
			currency = "USD"
		}
		if !currencyRe.MatchString(currency) {
			return fmt.Errorf("group %q: unit %q is not a currency", g.Keys, currency)
		}
		k := lineKey{month: start, service: service, charge: chargeTypeOf(recordType)}
		sum, ok := a.sums[k]
		if !ok {
			sum = &lineSum{amount: new(big.Rat), currency: currency}
			a.sums[k] = sum
		} else if sum.currency != currency {
			return fmt.Errorf("%s %s %s mixes %s and %s", start.Format("2006-01"), service, k.charge, sum.currency, currency)
		}
		sum.amount.Add(sum.amount, amount)
		sum.raw = raw
		sum.groups++
		if _, frac, ok := strings.Cut(raw, "."); ok {
			sum.scale = max(sum.scale, len(frac))
		}
	}
	return nil
}

// lines returns the summed lines: a final month covers its whole range, an estimated one its first day through
// yesterday (UTC), the last day with data.
func (a *accumulator) lines(today time.Time, provider, suffix string) ([]*billingv1.CostLine, error) {
	out := make([]*billingv1.CostLine, 0, len(a.sums))
	for k, sum := range a.sums {
		final := a.final[k.month]
		last := k.month.AddDate(0, 1, -1)
		if !final {
			if yesterday := today.AddDate(0, 0, -1); yesterday.Before(last) {
				last = yesterday
			}
			if last.Before(k.month) {
				last = k.month
			}
		}
		amount := sum.raw
		if sum.groups > 1 {
			// The sum of decimals of at most n fraction digits has at most n: exact.
			amount = sum.amount.FloatString(sum.scale)
		}
		service := k.service + suffix
		if utf8.RuneCountInString(service) > 200 || strings.ContainsFunc(service, unicode.IsControl) {
			return nil, fmt.Errorf("service %q: more than 200 characters, or a control character", service)
		}
		out = append(out, &billingv1.CostLine{
			Month:        k.month.Format("2006-01"),
			CoveredStart: k.month.Format(time.DateOnly),
			CoveredEnd:   last.Format(time.DateOnly),
			Service:      service,
			ChargeType:   k.charge,
			Category:     categoryOf(k.service, k.charge),
			Amount:       amount,
			Currency:     sum.currency,
			Final:        final,
			Provider:     provider,
		})
	}
	slices.SortFunc(out, func(x, y *billingv1.CostLine) int {
		if c := strings.Compare(x.Month, y.Month); c != 0 {
			return c
		}
		if c := strings.Compare(x.Service, y.Service); c != 0 {
			return c
		}
		return int(x.ChargeType) - int(y.ChargeType)
	})
	return out, nil
}
