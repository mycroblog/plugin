package exchangerate

import (
	"context"
	"errors"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"

	exchangeratev1 "github.com/mycroblog/plugin/gen/my/plugin/exchange_rate/v1"
	"github.com/mycroblog/plugin/gen/my/plugin/exchange_rate/v1/exchange_ratev1connect"
)

type fakeSource struct {
	quotes map[string]Quote
	err    error

	base  string
	asked []string
}

func (f *fakeSource) Rates(_ context.Context, base string, currencies []string) (map[string]Quote, error) {
	f.base, f.asked = base, currencies
	return f.quotes, f.err
}

func rat(s string) *big.Rat {
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		panic(s)
	}
	return r
}

var day = time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)

func newClient(t *testing.T, src Source) exchange_ratev1connect.ExchangeRateServiceClient {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(NewHandler(Options{Source: src, ProviderName: "Example", ProviderURL: "https://rates.example/", Logger: slog.New(slog.DiscardHandler)}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return exchange_ratev1connect.NewExchangeRateServiceClient(srv.Client(), srv.URL)
}

func TestGetRates(t *testing.T) {
	src := &fakeSource{quotes: map[string]Quote{
		"EUR": {Rate: rat("1.0815"), AsOf: day},
		"JPY": {Rate: rat("100/15137"), AsOf: day.Add(13 * time.Hour)},
		"XAU": {Rate: rat("0"), AsOf: day},            // not above zero: skipped
		"GBP": {Rate: rat("1.27"), AsOf: time.Time{}}, // no date: skipped
		"CHF": {Rate: rat("1.1"), AsOf: day},          // not asked for: left out
	}}
	res, err := newClient(t, src).GetRates(context.Background(), connect.NewRequest(&exchangeratev1.GetRatesRequest{
		BaseCurrency: "USD", Currencies: []string{"EUR", "GBP", "JPY", "USD", "XAU", "EUR", "XTS"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if src.base != "USD" || !slices.Equal(src.asked, []string{"EUR", "GBP", "JPY", "XAU", "XTS"}) {
		t.Errorf("asked %s for %v, want USD for EUR GBP JPY XAU XTS: the base and repeats left out", src.base, src.asked)
	}
	if res.Msg.GetProviderName() != "Example" || res.Msg.GetProviderUrl() != "https://rates.example/" {
		t.Errorf("provider = %q %q", res.Msg.GetProviderName(), res.Msg.GetProviderUrl())
	}
	var got []string
	for _, r := range res.Msg.GetRates() {
		got = append(got, r.GetCurrency()+" "+r.GetRate()+" "+r.GetAsOf())
	}
	want := []string{"EUR 1.0815 2026-12-09", "JPY 0.006606328863 2026-12-09"}
	if !slices.Equal(got, want) {
		t.Errorf("rates = %q, want %q", got, want)
	}
}

func TestGetRatesInvalid(t *testing.T) {
	for _, req := range []*exchangeratev1.GetRatesRequest{
		{BaseCurrency: "usd", Currencies: []string{"EUR"}},
		{BaseCurrency: "USD", Currencies: []string{"EURO"}},
		{BaseCurrency: "USD"},
		{BaseCurrency: "USD", Currencies: []string{"USD"}},
	} {
		src := &fakeSource{}
		_, err := newClient(t, src).GetRates(context.Background(), connect.NewRequest(req))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%v: err = %v, want InvalidArgument", req, err)
		}
		if src.asked != nil {
			t.Errorf("%v: the source was asked", req)
		}
	}
}

func TestGetRatesSourceError(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want connect.Code
	}{
		{errors.New("connection refused"), connect.CodeUnavailable},
		{connect.NewError(connect.CodeUnauthenticated, errors.New("invalid key")), connect.CodeUnauthenticated},
	} {
		_, err := newClient(t, &fakeSource{err: tt.err}).GetRates(context.Background(), connect.NewRequest(&exchangeratev1.GetRatesRequest{
			BaseCurrency: "USD", Currencies: []string{"EUR"},
		}))
		if connect.CodeOf(err) != tt.want {
			t.Errorf("%v: err = %v, want %v", tt.err, err, tt.want)
		}
	}
}

func TestFormatRate(t *testing.T) {
	for in, want := range map[string]string{
		"151.37":          "151.37",
		"151.370":         "151.37",
		"1":               "1",
		"100":             "100",
		"0.0066":          "0.0066",
		"1.3401e-7":       "0.00000013401",
		"2/3":             "0.666666666667",
		"999999999999.4":  "999999999999.4",
		"0.0000000000005": "0.000000000001", // rounds up to the 12th digit
		"0.0000000000004": "",               // rounds to zero
		"1000000000000":   "",               // 13 digits before the point
		"0":               "",
		"-1":              "",
	} {
		got, ok := FormatRate(rat(in))
		if got != want || ok != (want != "") {
			t.Errorf("FormatRate(%s) = %q, %v, want %q", in, got, ok, want)
		}
	}
	if _, ok := FormatRate(nil); ok {
		t.Error("FormatRate(nil) is ok")
	}
}

func TestCheckProvider(t *testing.T) {
	for _, tt := range []struct {
		name, url string
		ok        bool
	}{
		{"Frankfurter", "https://frankfurter.dev/", true},
		{"Frankfurter", "", true},
		{"", "", false},
		{"  ", "", false},
		{"two\nlines", "", false},
		{string(make([]rune, 101)), "", false},
		{"Example", "http://rates.example/", false},
		{"Example", "https://", false},
	} {
		if err := CheckProvider(tt.name, tt.url); (err == nil) != tt.ok {
			t.Errorf("CheckProvider(%q, %q) = %v, want ok %v", tt.name, tt.url, err, tt.ok)
		}
	}
}
