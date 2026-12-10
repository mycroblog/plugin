// Command my-exchange-rate-currencyfreaks is an exchange_rate plugin of mycroblog/my that gets the rates from
// CurrencyFreaks (https://currencyfreaks.com): the latest rates of an API key's plan, or without a key the daily rates
// of Open Rates.
package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	exchangerate "github.com/mycroblog/plugin/internal/exchange_rate"
	"github.com/mycroblog/plugin/internal/probe"
	"github.com/mycroblog/plugin/internal/server"
)

// Defaults of the provider that the server shows next to the rates.
const (
	DefaultProviderName = "CurrencyFreaks"
	DefaultProviderURL  = "https://currencyfreaks.com/"
)

func main() {
	var cfg server.Config
	cfg.RegisterFlags(flag.CommandLine)
	keyFile := flag.String("api-key-file", "", "file holding an API key of CurrencyFreaks (default: the CURRENCYFREAKS_API_KEY environment variable; without either, the daily rates of Open Rates)")
	apiURL := flag.String("api-url", DefaultAPIURL, "URL of the latest rates of CurrencyFreaks, asked with the API key")
	openRatesURL := flag.String("open-rates-url", DefaultOpenRatesURL, "URL of the daily rates of Open Rates, asked without an API key")
	providerName := flag.String("provider-name", DefaultProviderName, "the provider's name that the server shows next to the rates, at most 100 characters")
	providerURL := flag.String("provider-url", DefaultProviderURL, "an https page about the rates that the server links next to them; empty links none")
	timeout := flag.Duration("request-timeout", 15*time.Second, "timeout of each request to CurrencyFreaks")
	flag.Parse()

	fatal := func(code int, err error) {
		fmt.Fprintln(os.Stderr, "my-exchange-rate-currencyfreaks:", err)
		os.Exit(code)
	}
	if err := exchangerate.CheckProvider(*providerName, *providerURL); err != nil {
		fatal(2, fmt.Errorf("-provider-name, -provider-url: %w", err))
	}
	key := strings.TrimSpace(os.Getenv("CURRENCYFREAKS_API_KEY"))
	if *keyFile != "" {
		b, err := os.ReadFile(*keyFile)
		if err != nil {
			fatal(2, err)
		}
		key = strings.TrimSpace(string(b))
		if key == "" {
			fatal(2, fmt.Errorf("-api-key-file %s is empty", *keyFile))
		}
	}

	endpoint := *apiURL
	if key == "" {
		endpoint = *openRatesURL
		fmt.Fprintf(os.Stderr, "my-exchange-rate-currencyfreaks: no API key (-api-key-file or CURRENCYFREAKS_API_KEY): the daily rates of Open Rates, %s\n", endpoint)
	} else {
		fmt.Fprintf(os.Stderr, "my-exchange-rate-currencyfreaks: the latest rates of the API key, %s\n", endpoint)
	}
	client, err := NewClient(endpoint, key, *timeout)
	if err != nil {
		fatal(2, err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	mux := http.NewServeMux()
	mux.Handle(probe.NewHandler())
	mux.Handle(exchangerate.NewHandler(exchangerate.Options{
		Source:       client,
		ProviderName: strings.TrimSpace(*providerName),
		ProviderURL:  *providerURL,
	}))

	if err := server.Run(ctx, cfg, mux); err != nil {
		fatal(1, err)
	}
}
