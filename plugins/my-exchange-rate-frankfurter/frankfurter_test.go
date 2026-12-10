package main

import (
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

// fakeAPI serves GET /v2/rate/{base}/{quote} as Frankfurter does: the rate of a pair it knows, and 422 with
// {"status":422,"message":"invalid currency: XTS"} for a currency it does not.
type fakeAPI struct {
	rates map[string]string // "USD/JPY" → the JSON of its answer, or a bare number
	// status, when not 0, answers every request with it and body.
	status int
	body   string

	mu    sync.Mutex
	paths []string
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.paths = append(f.paths, r.URL.RequestURI())
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if f.status != 0 {
		w.WriteHeader(f.status)
		fmt.Fprint(w, f.body)
		return
	}
	pair, ok := strings.CutPrefix(r.URL.Path, "/v2/rate/")
	parts := strings.Split(pair, "/")
	if !ok || len(parts) != 2 {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"message":"not found"}`)
		return
	}
	v, ok := f.rates[strings.ToUpper(pair)]
	if !ok {
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprintf(w, `{"status":422,"message":"invalid currency: %s"}`, parts[0])
		return
	}
	if !strings.HasPrefix(v, "{") {
		v = fmt.Sprintf(`{"date":"2026-12-09","base":%q,"quote":%q,"rate":%s}`, parts[0], parts[1], v)
	}
	fmt.Fprint(w, v)
}

func newPlugin(t *testing.T, api *fakeAPI, providers string) exchange_ratev1connect.ExchangeRateServiceClient {
	t.Helper()
	upstream := httptest.NewServer(api)
	t.Cleanup(upstream.Close)
	logger := slog.New(slog.DiscardHandler)
	client, err := NewClient(upstream.URL+"/v2", providers, 0, logger)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle(exchangerate.NewHandler(exchangerate.Options{Source: client, ProviderName: DefaultProviderName, ProviderURL: DefaultProviderURL, Logger: logger}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return exchange_ratev1connect.NewExchangeRateServiceClient(srv.Client(), srv.URL, connect.WithProtoJSON())
}

func getRates(t *testing.T, c exchange_ratev1connect.ExchangeRateServiceClient, base string, currencies ...string) (*exchangeratev1.GetRatesResponse, error) {
	t.Helper()
	res, err := c.GetRates(context.Background(), connect.NewRequest(&exchangeratev1.GetRatesRequest{BaseCurrency: base, Currencies: currencies}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func rates(res *exchangeratev1.GetRatesResponse) []string {
	var out []string
	for _, r := range res.GetRates() {
		out = append(out, r.GetCurrency()+" "+r.GetRate()+" "+r.GetAsOf())
	}
	return out
}

func TestGetRates(t *testing.T) {
	api := &fakeAPI{rates: map[string]string{
		"EUR/JPY": "182.62",
		"USD/JPY": "160.95",
		"BTC/JPY": "14552000",
		"KRW/JPY": "0.10871",
		"IDR/JPY": "0.0093415",
		"XAU/JPY": `{"date":"2026-12-08","base":"XAU","quote":"JPY","rate":1.3401e+5}`,
	}}
	res, err := getRates(t, newPlugin(t, api, ""), "JPY", "BTC", "EUR", "IDR", "KRW", "USD", "XAU", "XTS")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"BTC 14552000 2026-12-09",
		"EUR 182.62 2026-12-09",
		"IDR 0.0093415 2026-12-09",
		"KRW 0.10871 2026-12-09",
		"USD 160.95 2026-12-09",
		"XAU 134010 2026-12-08",
	}
	if got := rates(res); !slices.Equal(got, want) {
		t.Errorf("rates = %q, want %q", got, want)
	}
	if res.GetProviderName() != "Frankfurter" || res.GetProviderUrl() != "https://frankfurter.dev/methodology/" {
		t.Errorf("provider = %q %q", res.GetProviderName(), res.GetProviderUrl())
	}
	slices.Sort(api.paths)
	wantPaths := []string{"/v2/rate/BTC/JPY", "/v2/rate/EUR/JPY", "/v2/rate/IDR/JPY", "/v2/rate/KRW/JPY", "/v2/rate/USD/JPY", "/v2/rate/XAU/JPY", "/v2/rate/XTS/JPY"}
	if !slices.Equal(api.paths, wantPaths) {
		t.Errorf("requests = %q, want %q", api.paths, wantPaths)
	}
}

func TestGetRatesProviders(t *testing.T) {
	api := &fakeAPI{rates: map[string]string{"EUR/USD": "1.1568"}}
	if _, err := getRates(t, newPlugin(t, api, "ECB,BOC"), "USD", "EUR"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"/v2/rate/EUR/USD?providers=ECB%2CBOC"}; !slices.Equal(api.paths, want) {
		t.Errorf("requests = %q, want %q", api.paths, want)
	}
}

func TestGetRatesFailure(t *testing.T) {
	for _, tt := range []struct {
		name string
		api  *fakeAPI
	}{
		{"unavailable", &fakeAPI{status: http.StatusServiceUnavailable, body: `{"message":"too many concurrent requests"}`}},
		{"throttled", &fakeAPI{status: http.StatusTooManyRequests, body: `slow down`}},
		{"bad request", &fakeAPI{status: http.StatusBadRequest, body: `{"message":"invalid providers"}`}},
		{"not JSON", &fakeAPI{rates: map[string]string{"EUR/USD": "<html>"}}},
		{"another pair", &fakeAPI{rates: map[string]string{"EUR/USD": `{"date":"2026-12-09","base":"USD","quote":"EUR","rate":0.86}`}}},
		{"no date", &fakeAPI{rates: map[string]string{"EUR/USD": `{"base":"EUR","quote":"USD","rate":1.1}`}}},
		{"zero", &fakeAPI{rates: map[string]string{"EUR/USD": "0"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := getRates(t, newPlugin(t, tt.api, ""), "USD", "EUR")
			if connect.CodeOf(err) != connect.CodeUnavailable {
				t.Errorf("err = %v, want Unavailable", err)
			}
		})
	}
}

// A currency that Frankfurter does not know gets no rate, and the call succeeds.
func TestGetRatesUnknown(t *testing.T) {
	res, err := getRates(t, newPlugin(t, &fakeAPI{rates: map[string]string{"EUR/USD": "1.1568"}}, ""), "USD", "EUR", "XTS")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := rates(res), []string{"EUR 1.1568 2026-12-09"}; !slices.Equal(got, want) {
		t.Errorf("rates = %q, want %q", got, want)
	}
}

func TestNewClient(t *testing.T) {
	for _, u := range []string{"ftp://example.com/", "api.frankfurter.dev", "https://"} {
		if _, err := NewClient(u, "", 0, slog.Default()); err == nil {
			t.Errorf("NewClient(%q) succeeded", u)
		}
	}
}
