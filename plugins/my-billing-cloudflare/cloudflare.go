package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/cloudflare/cloudflare-go/v7"
	"github.com/cloudflare/cloudflare-go/v7/billing"
	"github.com/cloudflare/cloudflare-go/v7/option"
)

// DefaultAPIURL is the base of Cloudflare's API.
const DefaultAPIURL = "https://api.cloudflare.com/client/v4/"

// maxBody bounds an answer of Cloudflare: a cycle of 31 days, each day a record per metric and zone.
const maxBody = 64 << 20

// accountIDPattern is an account ID of Cloudflare, as the API reference gives it.
var accountIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// currencyPattern is an ISO 4217 code.
var currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)

// costFields are the cost fields of a record the API reference documents, each read from the record's own JSON: the
// SDK decodes them into float64, which would round them. Each gives the raw JSON, and whether it is null or missing.
var costFields = map[string]func(r *billing.UsageGetAccountUsageV1Response) (string, bool){
	"ContractedCost": func(r *billing.UsageGetAccountUsageV1Response) (string, bool) {
		return r.JSON.ContractedCost.Raw(), r.JSON.ContractedCost.IsNull()
	},
	"BilledCost": func(r *billing.UsageGetAccountUsageV1Response) (string, bool) {
		return r.JSON.BilledCost.Raw(), r.JSON.BilledCost.IsNull()
	},
	"EffectiveCost": func(r *billing.UsageGetAccountUsageV1Response) (string, bool) {
		return r.JSON.EffectiveCost.Raw(), r.JSON.EffectiveCost.IsNull()
	},
	"ListCost": func(r *billing.UsageGetAccountUsageV1Response) (string, bool) {
		return r.JSON.ListCost.Raw(), r.JSON.ListCost.IsNull()
	},
}

// Subscription is a usage-based subscription of the account, its timestamps as the info endpoint gives them.
type Subscription struct {
	ID     string
	Start  time.Time
	Anchor time.Time
	// End is zero for an active subscription, and when it was cancelled otherwise.
	End time.Time
}

// Record is one billable metric of the account on one UTC day.
type Record struct {
	// Day is the day of the charge period, at 00:00 UTC.
	Day time.Time
	// Family is ServiceFamilyName, the product (R2, Workers, D1), and Service is ServiceName, its metric.
	Family, Service string
	Description     string
	Subscription    string
	ZoneID          string
	ZoneName        string
	Currency        string
	// Cost is the field of -cost, unrounded.
	Cost *big.Rat
}

// Product is the record's product: ServiceFamilyName, or ServiceName when the family is empty.
func (r Record) Product() string {
	if r.Family != "" {
		return r.Family
	}
	return r.Service
}

// ErrInvalidResponse says that an answer of Cloudflare is not usable.
var ErrInvalidResponse = errors.New("cloudflare: the answer is not usable")

// StatusError is a failed call that got an answer, with its HTTP status, whatever the SDK made of its body.
type StatusError struct {
	Status int
	Err    error
}

func (e *StatusError) Error() string { return fmt.Sprintf("cloudflare: HTTP %d: %v", e.Status, e.Err) }
func (e *StatusError) Unwrap() error { return e.Err }

// Client reads the billable usage of one account (Version 1) through cloudflare-go.
type Client struct {
	accountID string
	cost      func(r *billing.UsageGetAccountUsageV1Response) (string, bool)
	usage     *billing.UsageService
}

// NewClient returns the client of an account, with the API token and the cost field of -cost. The SDK's service is
// built from these options alone, never from cloudflare.DefaultClientOptions, which would read CLOUDFLARE_API_TOKEN,
// CLOUDFLARE_BASE_URL, CLOUDFLARE_CUSTOM_HEADERS, and the other CLOUDFLARE_* variables. It does not retry: the server
// retries throttling and unavailability itself, and each request counts against max_requests. It follows no redirect,
// so that the token goes to apiURL alone.
func NewClient(apiURL, token, accountID, costField string, timeout time.Duration) (*Client, error) {
	if !accountIDPattern.MatchString(accountID) {
		return nil, fmt.Errorf("account ID %q is not 32 lowercase hexadecimal digits", accountID)
	}
	cost, ok := costFields[costField]
	if !ok {
		return nil, fmt.Errorf("-cost %q is not ContractedCost, BilledCost, EffectiveCost, or ListCost", costField)
	}
	httpClient := &http.Client{
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &Client{
		accountID: accountID,
		cost:      cost,
		usage: billing.NewUsageService(
			option.WithBaseURL(apiURL),
			option.WithHTTPClient(httpClient),
			option.WithAPIToken(token),
			option.WithMaxRetries(0),
			option.WithMiddleware(limitBody),
		),
	}, nil
}

// limitBody fails the reading of an answer longer than maxBody.
func limitBody(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
	res, err := next(req)
	if err == nil && res.Body != nil {
		res.Body = &limitedBody{r: io.LimitReader(res.Body, maxBody+1), c: res.Body}
	}
	return res, err
}

type limitedBody struct {
	r    io.Reader
	c    io.Closer
	read int64
}

func (b *limitedBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.read += int64(n)
	if b.read > maxBody {
		return n, fmt.Errorf("%w: longer than %d bytes", ErrInvalidResponse, maxBody)
	}
	return n, err
}

func (b *limitedBody) Close() error { return b.c.Close() }

// callError keeps the status of the answer, if any, with the error of a call.
func callError(res *http.Response, err error) error {
	if res != nil && res.StatusCode != http.StatusOK {
		return &StatusError{Status: res.StatusCode, Err: err}
	}
	return err
}

// Subscriptions reads /accounts/{account_id}/billable-usage/info: whether the account's billable usage is covered,
// and its subscriptions.
func (c *Client) Subscriptions(ctx context.Context) (bool, []Subscription, error) {
	var res *http.Response
	info, err := c.usage.GetAccountUsageInfoV1(ctx, billing.UsageGetAccountUsageInfoV1Params{AccountID: cloudflare.F(c.accountID)}, option.WithResponseInto(&res))
	if err != nil {
		return false, nil, callError(res, err)
	}
	if info.JSON.Covered.IsNull() || info.JSON.Covered.IsInvalid() {
		return false, nil, fmt.Errorf("%w: the info has no covered", ErrInvalidResponse)
	}
	subs := make([]Subscription, 0, len(info.Subscriptions))
	for _, s := range info.Subscriptions {
		j := s.JSON
		if j.StartTimestamp.IsNull() || j.StartTimestamp.IsInvalid() || j.BillingCycleAnchorTimestamp.IsNull() || j.BillingCycleAnchorTimestamp.IsInvalid() {
			return false, nil, fmt.Errorf("%w: subscription %q without its start or billing cycle anchor", ErrInvalidResponse, s.ID)
		}
		if j.EndTimestamp.IsInvalid() {
			return false, nil, fmt.Errorf("%w: subscription %q ends at %s", ErrInvalidResponse, s.ID, j.EndTimestamp.Raw())
		}
		sub := Subscription{ID: s.ID, Start: s.StartTimestamp.UTC(), Anchor: s.BillingCycleAnchorTimestamp.UTC()}
		if !j.EndTimestamp.IsNull() {
			sub.End = s.EndTimestamp.UTC()
		}
		subs = append(subs, sub)
	}
	return info.Covered, subs, nil
}

// Records reads /accounts/{account_id}/billable-usage from the day from to the day to, both at 00:00 UTC.
func (c *Client) Records(ctx context.Context, from, to time.Time) ([]Record, error) {
	var res *http.Response
	params := billing.UsageGetAccountUsageV1Params{
		AccountID: cloudflare.F(c.accountID),
		From:      cloudflare.F(from),
		To:        cloudflare.F(to),
	}
	got, err := c.usage.GetAccountUsageV1(ctx, params, option.WithResponseInto(&res))
	if err != nil {
		return nil, callError(res, err)
	}
	if got == nil {
		return nil, nil
	}
	out := make([]Record, 0, len(*got))
	for i := range *got {
		r, err := c.record(&(*got)[i])
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func (c *Client) record(r *billing.UsageGetAccountUsageV1Response) (Record, error) {
	j := r.JSON
	if j.ChargePeriodStart.IsNull() || j.ChargePeriodStart.IsInvalid() || j.ChargePeriodEnd.IsNull() || j.ChargePeriodEnd.IsInvalid() {
		return Record{}, fmt.Errorf("%w: a record of %q without its charge period", ErrInvalidResponse, r.ServiceName)
	}
	day := dateOf(r.ChargePeriodStart)
	// Each record is one metric of one day; one over more days has no single month.
	if n := dateOf(r.ChargePeriodEnd).Sub(day) / (24 * time.Hour); n > 1 || n < 0 {
		return Record{}, fmt.Errorf("%w: a record of %q from %s to %s", ErrInvalidResponse, r.ServiceName,
			r.ChargePeriodStart.UTC().Format(time.RFC3339), r.ChargePeriodEnd.UTC().Format(time.RFC3339))
	}
	raw, null := c.cost(r)
	cost, ok := new(big.Rat).SetString(raw)
	if null || !ok {
		return Record{}, fmt.Errorf("%w: a record of %q costs %q", ErrInvalidResponse, r.ServiceName, raw)
	}
	currency := strings.ToUpper(strings.TrimSpace(r.BillingCurrency))
	if !currencyPattern.MatchString(currency) {
		return Record{}, fmt.Errorf("%w: a record of %q in the currency %q", ErrInvalidResponse, r.ServiceName, r.BillingCurrency)
	}
	return Record{
		Day:          day,
		Family:       strings.TrimSpace(r.ServiceFamilyName),
		Service:      strings.TrimSpace(r.ServiceName),
		Description:  r.ChargeDescription,
		Subscription: r.SubscriptionID,
		ZoneID:       r.ZoneID,
		ZoneName:     r.ZoneName,
		Currency:     currency,
		Cost:         cost,
	}, nil
}

// dateOf returns the day of t, at 00:00 UTC.
func dateOf(t time.Time) time.Time {
	y, m, d := t.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}
