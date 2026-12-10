package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	exchangerate "github.com/mycroblog/plugin/internal/exchange_rate"
)

// DefaultAPIURL is the base of Frankfurter's public API, version 2.
const DefaultAPIURL = "https://api.frankfurter.dev/v2/"

// maxBody bounds an answer of Frankfurter: one rate is under 100 bytes.
const maxBody = 1 << 20

// concurrency bounds the requests to Frankfurter at once: one per currency.
const concurrency = 4

// Client reads the rates of Frankfurter, one currency per request: Frankfurter fails a request of several currencies
// when it knows one of them not, and a pair asked in its own direction keeps the digits that Frankfurter rounds to.
type Client struct {
	base      *url.URL
	providers string
	http      *http.Client
	logger    *slog.Logger
}

// NewClient returns a client of the API at apiURL. providers, when not empty, are the comma-separated keys of the
// providers or datasets to blend (Frankfurter's providers parameter), such as ECB; empty blends them all.
func NewClient(apiURL, providers string, timeout time.Duration, logger *slog.Logger) (*Client, error) {
	u, err := url.Parse(apiURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("-api-url %q is not an http or https URL", apiURL)
	}
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	return &Client{base: u, providers: providers, http: &http.Client{Timeout: timeout}, logger: logger}, nil
}

// Rates asks for the rate of each currency to base. A currency that Frankfurter does not know (404 or 422) gets none.
func (c *Client) Rates(ctx context.Context, base string, currencies []string) (map[string]exchangerate.Quote, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		mu     sync.Mutex
		quotes = map[string]exchangerate.Quote{}
		errs   []error
		wg     sync.WaitGroup
		slots  = make(chan struct{}, concurrency)
	)
	for _, cur := range currencies {
		wg.Go(func() {
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-ctx.Done():
				return
			}
			q, ok, err := c.rate(ctx, cur, base)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				errs = append(errs, fmt.Errorf("%s: %w", cur, err))
				cancel()
			case ok:
				quotes[cur] = q
			}
		})
	}
	wg.Wait()
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return quotes, nil
}

// answer is a rate of Frankfurter: GET /v2/rate/{base}/{quote}.
type answer struct {
	Date  string      `json:"date"`
	Base  string      `json:"base"`
	Quote string      `json:"quote"`
	Rate  json.Number `json:"rate"`
}

// rate asks how many units of base one unit of cur is worth: Frankfurter's rate of the pair cur/base.
func (c *Client) rate(ctx context.Context, cur, base string) (exchangerate.Quote, bool, error) {
	u := c.base.JoinPath("rate", cur, base)
	if c.providers != "" {
		u.RawQuery = url.Values{"providers": {c.providers}}.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return exchangerate.Quote{}, false, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return exchangerate.Quote{}, false, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		return exchangerate.Quote{}, false, fmt.Errorf("GET %s: %w", u.Redacted(), err)
	}
	if len(body) > maxBody {
		return exchangerate.Quote{}, false, fmt.Errorf("GET %s: the answer is over %d bytes", u.Redacted(), maxBody)
	}
	switch {
	case res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusUnprocessableEntity:
		// Frankfurter does not know the currency, or has no rate of the pair: {"message": "invalid currency: XTS"}.
		c.logger.Info("frankfurter has no rate", slog.String("currency", cur), slog.String("base", base),
			slog.Int("status", res.StatusCode), slog.String("message", message(body)))
		return exchangerate.Quote{}, false, nil
	case res.StatusCode != http.StatusOK:
		return exchangerate.Quote{}, false, fmt.Errorf("GET %s: HTTP %d: %s", u.Redacted(), res.StatusCode, message(body))
	}

	var a answer
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&a); err != nil {
		return exchangerate.Quote{}, false, fmt.Errorf("GET %s: the answer is not a rate: %w", u.Redacted(), err)
	}
	if !strings.EqualFold(a.Base, cur) || !strings.EqualFold(a.Quote, base) {
		return exchangerate.Quote{}, false, fmt.Errorf("GET %s: the answer is the rate of %s/%s", u.Redacted(), a.Base, a.Quote)
	}
	rate, ok := new(big.Rat).SetString(a.Rate.String())
	if !ok || rate.Sign() <= 0 {
		return exchangerate.Quote{}, false, fmt.Errorf("GET %s: the rate %q is not a number above zero", u.Redacted(), a.Rate)
	}
	asOf, err := time.Parse(time.DateOnly, a.Date)
	if err != nil {
		return exchangerate.Quote{}, false, fmt.Errorf("GET %s: the date %q is not YYYY-MM-DD", u.Redacted(), a.Date)
	}
	return exchangerate.Quote{Rate: rate, AsOf: asOf}, true, nil
}

// message is the message of an error of Frankfurter, {"status": 422, "message": "..."}, or the start of a body that is
// not one.
func message(body []byte) string {
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &e) == nil && e.Message != "" {
		return e.Message
	}
	s := strings.ToValidUTF8(string(body), "?")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}
