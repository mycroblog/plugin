package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"

	"connectrpc.com/connect"

	exchangerate "github.com/mycroblog/plugin/internal/exchange_rate"
)

// The endpoints of CurrencyFreaks: the latest rates of an API key, and Open Rates, the daily rates without a key.
const (
	DefaultAPIURL       = "https://api.currencyfreaks.com/v2.0/rates/latest"
	DefaultOpenRatesURL = "https://open-rates.currencyfreaks.com/rates"
)

// maxBody bounds an answer of CurrencyFreaks: the rates of about a thousand currencies, crypto ones included.
const maxBody = 4 << 20

// pivot is the base of the rates that the plugin asks for: the default of CurrencyFreaks, which every plan has.
const pivot = "USD"

// Client reads the latest rates of CurrencyFreaks in one request, all currencies to USD, and crosses them to the base
// currency. It never asks for symbols: CurrencyFreaks fails a request of a symbol it has no rate of.
type Client struct {
	endpoint *url.URL
	// apiKey is empty for Open Rates. It goes in the query, as CurrencyFreaks wants it, so no error, log, or redirect
	// carries the URL with it.
	apiKey string
	http   *http.Client
}

// NewClient returns a client of the endpoint, with an API key, or of Open Rates without one.
func NewClient(endpoint, apiKey string, timeout time.Duration) (*Client, error) {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.RawQuery != "" {
		return nil, fmt.Errorf("%q is not an http or https URL without a query", endpoint)
	}
	return &Client{
		endpoint: u,
		apiKey:   apiKey,
		http: &http.Client{
			Timeout: timeout,
			// A redirect would carry the key elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// latest is an answer of CurrencyFreaks. With a key, the date is "2026-08-25 12:43:00+00" and each rate a string;
// Open Rates answers "2026-01-15" and numbers.
type latest struct {
	Date  string                     `json:"date"`
	Base  string                     `json:"base"`
	Rates map[string]json.RawMessage `json:"rates"`
}

// Rates asks for the latest rates and gives each currency's in base: base per USD over the currency per USD. A
// currency without a rate, or a base without one, gets none.
func (c *Client) Rates(ctx context.Context, base string, currencies []string) (map[string]exchangerate.Quote, error) {
	l, err := c.latest(ctx)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(l.Base, pivot) {
		return nil, fmt.Errorf("currencyfreaks: the rates are to %q, not to %s", l.Base, pivot)
	}
	asOf, err := parseDate(l.Date)
	if err != nil {
		return nil, err
	}
	perUSD := func(code string) (*big.Rat, bool) {
		if code == pivot {
			return big.NewRat(1, 1), true
		}
		raw, ok := l.Rates[code]
		if !ok {
			return nil, false
		}
		r, ok := parseRate(raw)
		return r, ok && r.Sign() > 0
	}
	quotes := map[string]exchangerate.Quote{}
	b, ok := perUSD(base)
	if !ok {
		return quotes, nil
	}
	for _, cur := range currencies {
		v, ok := perUSD(cur)
		if !ok {
			continue
		}
		quotes[cur] = exchangerate.Quote{Rate: new(big.Rat).Quo(b, v), AsOf: asOf}
	}
	return quotes, nil
}

func (c *Client) latest(ctx context.Context) (latest, error) {
	u := *c.endpoint
	if c.apiKey != "" {
		u.RawQuery = url.Values{"apikey": {c.apiKey}}.Encode()
	}
	where := c.endpoint.Redacted()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return latest{}, fmt.Errorf("currencyfreaks: GET %s: %w", where, err)
	}
	req.Header.Set("Accept", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		// *url.Error holds the URL, and so the key: keep only its cause.
		if ue := new(url.Error); errors.As(err, &ue) {
			err = ue.Err
		}
		return latest{}, fmt.Errorf("currencyfreaks: GET %s: %w", where, err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		return latest{}, fmt.Errorf("currencyfreaks: GET %s: %w", where, err)
	}
	if len(body) > maxBody {
		return latest{}, fmt.Errorf("currencyfreaks: GET %s: the answer is over %d bytes", where, maxBody)
	}
	if res.StatusCode != http.StatusOK {
		err := fmt.Errorf("currencyfreaks: GET %s: HTTP %d: %s", where, res.StatusCode, message(body))
		switch res.StatusCode {
		case http.StatusBadRequest, http.StatusUnauthorized:
			// No key, or one that is invalid or inactive.
			return latest{}, connect.NewError(connect.CodeUnauthenticated, err)
		case http.StatusPaymentRequired, http.StatusForbidden:
			return latest{}, connect.NewError(connect.CodePermissionDenied, err)
		case http.StatusTooManyRequests:
			// The quota of the plan is spent.
			return latest{}, connect.NewError(connect.CodeResourceExhausted, err)
		}
		return latest{}, err
	}
	var l latest
	if err := json.Unmarshal(body, &l); err != nil {
		return latest{}, fmt.Errorf("currencyfreaks: GET %s: the answer is not rates: %w", where, err)
	}
	if l.Rates == nil {
		return latest{}, fmt.Errorf("currencyfreaks: GET %s: the answer has no rates", where)
	}
	return l, nil
}

// parseDate reads the date of an answer, "2026-08-25 12:43:00+00" or "2026-08-25", in UTC.
func parseDate(s string) (time.Time, error) {
	for _, layout := range []string{"2006-01-02 15:04:05-07", "2006-01-02 15:04:05Z07:00", time.RFC3339, time.DateOnly} {
		if t, err := time.Parse(layout, s); err == nil {
			t = t.UTC()
			return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC), nil
		}
	}
	return time.Time{}, fmt.Errorf("currencyfreaks: the date %q of the rates is not one", s)
}

// parseRate reads a rate, a string such as "151.37" or a number such as 1.3401e-7.
func parseRate(raw json.RawMessage) (*big.Rat, bool) {
	s := string(bytes.TrimSpace(raw))
	if strings.HasPrefix(s, `"`) {
		if json.Unmarshal(raw, &s) != nil {
			return nil, false
		}
	}
	return new(big.Rat).SetString(strings.TrimSpace(s))
}

// message is the message of an error of CurrencyFreaks, {"status": 401, "error": "...", "message": "..."}, or the
// start of a body that is not one.
func message(body []byte) string {
	var e struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &e) == nil && (e.Message != "" || e.Error != "") {
		return strings.TrimSpace(e.Error + ": " + e.Message)
	}
	s := strings.ToValidUTF8(string(body), "?")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}
