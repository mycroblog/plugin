// Package exchangerate implements the shared half of the exchange_rate kind (my.plugin.exchange_rate.v1): it checks the
// request, asks a Source for the rates, and answers them as the server reads them. A plugin brings the Source of its
// provider.
package exchangerate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect"

	exchangeratev1 "github.com/mycroblog/plugin/gen/my/plugin/exchange_rate/v1"
	"github.com/mycroblog/plugin/gen/my/plugin/exchange_rate/v1/exchange_ratev1connect"
)

// Quote is a provider's rate of one currency.
type Quote struct {
	// Rate is how many units of the base currency one unit of the currency is worth.
	Rate *big.Rat
	// AsOf is the provider's date of the rate; only its year, month, and day count.
	AsOf time.Time
}

// Source gets the rates of a provider.
type Source interface {
	// Rates returns the rate of each currency to base that the provider has, by currency. A currency it has no rate of is
	// left out, and is not an error. base is never among currencies.
	Rates(ctx context.Context, base string, currencies []string) (map[string]Quote, error)
}

// Options are those of NewHandler.
type Options struct {
	Source Source
	// ProviderName and ProviderURL are those of every answer: check them with CheckProvider.
	ProviderName string
	ProviderURL  string
	// Logger logs each call; nil is slog.Default.
	Logger *slog.Logger
}

// NewHandler returns the path and the handler of ExchangeRateService.
func NewHandler(o Options, opts ...connect.HandlerOption) (string, http.Handler) {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return exchange_ratev1connect.NewExchangeRateServiceHandler(&service{o: o}, opts...)
}

// MaxProviderName is the length of the provider's name the server takes, in characters.
const MaxProviderName = 100

// Digits of a rate the server takes, before the point and after it.
const (
	MaxIntegerDigits  = 12
	MaxFractionDigits = 12
)

// CheckProvider says why the server would refuse the provider's name or drop its URL: the name must be one line of at
// most MaxProviderName characters, and the URL, if any, an https URL.
func CheckProvider(name, rawURL string) error {
	switch n := strings.TrimSpace(name); {
	case n == "":
		return errors.New("the provider's name is empty")
	case !utf8.ValidString(n) || utf8.RuneCountInString(n) > MaxProviderName:
		return fmt.Errorf("the provider's name is longer than %d characters", MaxProviderName)
	case strings.ContainsFunc(n, unicode.IsControl):
		return errors.New("the provider's name is not one line")
	}
	if rawURL == "" {
		return nil
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("the provider's URL %q is not an https URL", rawURL)
	}
	return nil
}

// currencyPattern is an ISO 4217 code.
var currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)

// IsCurrency reports whether code is an ISO 4217 code: three upper-case letters.
func IsCurrency(code string) bool { return currencyPattern.MatchString(code) }

// FormatRate writes a rate as the server takes it: a decimal without sign, exponent, or grouping, rounded to
// MaxFractionDigits after the point, without trailing zeros. It is false for a rate that is not above zero, that rounds
// to zero, or that has more than MaxIntegerDigits before the point.
func FormatRate(r *big.Rat) (string, bool) {
	if r == nil || r.Sign() <= 0 {
		return "", false
	}
	s := r.FloatString(MaxFractionDigits)
	s = strings.TrimRight(s, "0")
	s = strings.TrimSuffix(s, ".")
	whole, _, _ := strings.Cut(s, ".")
	if len(whole) > MaxIntegerDigits || strings.Trim(s, "0.") == "" {
		return "", false
	}
	return s, true
}

type service struct {
	o Options
}

func (s *service) GetRates(ctx context.Context, req *connect.Request[exchangeratev1.GetRatesRequest]) (*connect.Response[exchangeratev1.GetRatesResponse], error) {
	start := time.Now()
	base := req.Msg.GetBaseCurrency()
	if !IsCurrency(base) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("base_currency %q is not an ISO 4217 code", base))
	}
	var currencies []string
	for _, c := range req.Msg.GetCurrencies() {
		if !IsCurrency(c) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("currency %q is not an ISO 4217 code", c))
		}
		if c != base && !slices.Contains(currencies, c) {
			currencies = append(currencies, c)
		}
	}
	if len(currencies) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("no currency other than the base currency"))
	}

	quotes, err := s.o.Source.Rates(ctx, base, currencies)
	if err != nil {
		s.o.Logger.Warn("exchange rates failed", slog.String("base", base), slog.Any("currencies", currencies),
			slog.Duration("duration", time.Since(start)), slog.Any("error", err))
		if ce := new(connect.Error); errors.As(err, &ce) {
			return nil, ce
		}
		if ctx.Err() != nil {
			return nil, connect.NewError(connect.CodeDeadlineExceeded, err)
		}
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}

	res := &exchangeratev1.GetRatesResponse{ProviderName: s.o.ProviderName, ProviderUrl: s.o.ProviderURL}
	var missing []string
	for _, c := range currencies {
		q, ok := quotes[c]
		if !ok {
			missing = append(missing, c)
			continue
		}
		rate, ok := FormatRate(q.Rate)
		if !ok || q.AsOf.IsZero() {
			s.o.Logger.Warn("exchange rate skipped: not a rate the server takes", slog.String("currency", c), slog.String("base", base),
				slog.String("rate", ratString(q.Rate)), slog.Time("as_of", q.AsOf))
			missing = append(missing, c)
			continue
		}
		res.Rates = append(res.Rates, &exchangeratev1.Rate{Currency: c, Rate: rate, AsOf: q.AsOf.Format(time.DateOnly)})
	}
	s.o.Logger.Info("exchange rates", slog.String("base", base), slog.Int("rates", len(res.Rates)),
		slog.Any("missing", missing), slog.Duration("duration", time.Since(start)))
	return connect.NewResponse(res), nil
}

func ratString(r *big.Rat) string {
	if r == nil {
		return "<nil>"
	}
	return r.RatString()
}
