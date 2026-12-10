package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"

	exchangeratev1 "github.com/mycroblog/plugin/gen/my/plugin/exchange_rate/v1"
	"github.com/mycroblog/plugin/gen/my/plugin/exchange_rate/v1/exchange_ratev1connect"
	exchangerate "github.com/mycroblog/plugin/internal/exchange_rate"
)

const key = "0123456789abcdef0123456789abcdef"

// keyed is an answer of the latest rates with an API key, as the API reference gives it: strings, and a date with a time.
const keyed = `{"date":"2026-12-10 12:43:00+00","base":"USD","rates":{"EUR":"0.8584","JPY":"160.95","GBP":"0.7512","USD":"1.0","BTC":"0.0000108147","KRW":"1480.6"}}`

// open is an answer of Open Rates: numbers, and a date alone.
const open = `{"date":"2026-12-10","base":"USD","rates":{"EUR":0.8584,"JPY":160.95,"BTC":1.08147e-5}}`

type fakeAPI struct {
	status int
	body   string
	// redirect answers every call with a redirect there.
	redirect string

	mu      sync.Mutex
	queries []string
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.queries = append(f.queries, r.URL.RawQuery)
	f.mu.Unlock()
	if f.redirect != "" {
		http.Redirect(w, r, f.redirect, http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if f.status != 0 {
		w.WriteHeader(f.status)
	}
	fmt.Fprint(w, f.body)
}

func newPlugin(t *testing.T, api *fakeAPI, apiKey string, logs *bytes.Buffer) exchange_ratev1connect.ExchangeRateServiceClient {
	t.Helper()
	upstream := httptest.NewServer(api)
	t.Cleanup(upstream.Close)
	client, err := NewClient(upstream.URL+"/v2.0/rates/latest", apiKey, 0)
	if err != nil {
		t.Fatal(err)
	}
	var logger *slog.Logger
	if logs != nil {
		logger = slog.New(slog.NewTextHandler(logs, nil))
	} else {
		logger = slog.New(slog.DiscardHandler)
	}
	mux := http.NewServeMux()
	mux.Handle(exchangerate.NewHandler(exchangerate.Options{Source: client, ProviderName: DefaultProviderName, ProviderURL: DefaultProviderURL, Logger: logger}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return exchange_ratev1connect.NewExchangeRateServiceClient(srv.Client(), srv.URL, connect.WithProtoJSON())
}

func getRates(c exchange_ratev1connect.ExchangeRateServiceClient, base string, currencies ...string) ([]string, error) {
	res, err := c.GetRates(context.Background(), connect.NewRequest(&exchangeratev1.GetRatesRequest{BaseCurrency: base, Currencies: currencies}))
	if err != nil {
		return nil, err
	}
	if res.Msg.GetProviderName() != "CurrencyFreaks" || res.Msg.GetProviderUrl() != "https://currencyfreaks.com/" {
		return nil, fmt.Errorf("provider = %q %q", res.Msg.GetProviderName(), res.Msg.GetProviderUrl())
	}
	var out []string
	for _, r := range res.Msg.GetRates() {
		out = append(out, r.GetCurrency()+" "+r.GetRate()+" "+r.GetAsOf())
	}
	return out, nil
}

func TestGetRates(t *testing.T) {
	for _, tt := range []struct {
		name   string
		body   string
		apiKey string
		query  string
		base   string
		asked  []string
		want   []string
	}{
		{
			name: "to USD", body: keyed, apiKey: key, query: "apikey=" + key, base: "USD",
			asked: []string{"EUR", "JPY", "XTS"},
			want:  []string{"EUR 1.16495806151 2026-12-10", "JPY 0.006213109661 2026-12-10"},
		},
		{
			name: "to JPY, crossed", body: keyed, apiKey: key, query: "apikey=" + key, base: "JPY",
			asked: []string{"BTC", "EUR", "KRW", "USD"},
			want: []string{
				"BTC 14882521.013065549669 2026-12-10",
				"EUR 187.5 2026-12-10",
				"KRW 0.108705930028 2026-12-10",
				"USD 160.95 2026-12-10",
			},
		},
		{
			name: "Open Rates", body: open, base: "JPY",
			asked: []string{"BTC", "EUR", "GBP", "USD"},
			want: []string{
				"BTC 14882521.013065549669 2026-12-10",
				"EUR 187.5 2026-12-10",
				"USD 160.95 2026-12-10",
			},
		},
		{
			name: "a base without a rate", body: open, base: "XTS",
			asked: []string{"EUR", "USD"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			api := &fakeAPI{body: tt.body}
			got, err := getRates(newPlugin(t, api, tt.apiKey, nil), tt.base, tt.asked...)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("rates = %q, want %q", got, tt.want)
			}
			if want := []string{tt.query}; !slices.Equal(api.queries, want) {
				t.Errorf("queries = %q, want %q", api.queries, want)
			}
		})
	}
}

func TestGetRatesFailure(t *testing.T) {
	for _, tt := range []struct {
		name string
		api  *fakeAPI
		want connect.Code
	}{
		{"invalid key", &fakeAPI{status: 401, body: `{"timestamp":1788425488646,"status":401,"error":"Invalid Api Access Exception","message":"Provided API key is invalid.","path":"/v2.0/rates/latest"}`}, connect.CodeUnauthenticated},
		{"no key", &fakeAPI{status: 400, body: `{"status":400,"message":"Please provide API Key to use CurrencyFreaks API."}`}, connect.CodeUnauthenticated},
		{"plan", &fakeAPI{status: 402, body: `{"status":402,"message":"This feature is available on Growth plan and onwards!"}`}, connect.CodePermissionDenied},
		{"quota", &fakeAPI{status: 429, body: `{"status":429,"message":"You have exceeded the limit of 15000 requests"}`}, connect.CodeResourceExhausted},
		{"unavailable", &fakeAPI{status: 502, body: `<html>Bad Gateway</html>`}, connect.CodeUnavailable},
		{"not JSON", &fakeAPI{body: `<html>`}, connect.CodeUnavailable},
		{"no rates", &fakeAPI{body: `{"date":"2026-12-10","base":"USD"}`}, connect.CodeUnavailable},
		{"another base", &fakeAPI{body: `{"date":"2026-12-10","base":"EUR","rates":{"JPY":"182.62"}}`}, connect.CodeUnavailable},
		{"no date", &fakeAPI{body: `{"base":"USD","rates":{"JPY":"160.95"}}`}, connect.CodeUnavailable},
		{"redirect", &fakeAPI{redirect: "https://elsewhere.example/"}, connect.CodeUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			_, err := getRates(newPlugin(t, tt.api, key, &logs), "USD", "EUR")
			if connect.CodeOf(err) != tt.want {
				t.Errorf("err = %v, want %v", err, tt.want)
			}
			if strings.Contains(logs.String(), key) || err != nil && strings.Contains(err.Error(), key) {
				t.Errorf("the API key is in the error or the log:\n%v\n%s", err, logs.String())
			}
		})
	}
}

// A transport error must not carry the URL, which holds the key.
func TestTransportErrorHidesKey(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	c, err := NewClient(url+"/v2.0/rates/latest", key, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Rates(context.Background(), "USD", []string{"EUR"})
	if err == nil || strings.Contains(err.Error(), key) {
		t.Errorf("err = %v, want an error without the key", err)
	}
}

func TestParseDate(t *testing.T) {
	for in, want := range map[string]string{
		"2026-08-25 12:43:00+00": "2026-08-25",
		"2026-08-25 23:43:00-05": "2026-08-26",
		"2026-08-25":             "2026-08-25",
		"2026-08-25T12:43:00Z":   "2026-08-25",
	} {
		got, err := parseDate(in)
		if err != nil || got.Format("2006-01-02") != want {
			t.Errorf("parseDate(%q) = %v, %v, want %s", in, got, err, want)
		}
	}
	if _, err := parseDate("yesterday"); err == nil {
		t.Error(`parseDate("yesterday") succeeded`)
	}
}
