// Command my-exchange-rate-frankfurter is an exchange_rate plugin of mycroblog/my that gets the rates from Frankfurter
// (https://frankfurter.dev), which blends the reference rates of central banks and other official institutions.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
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
	DefaultProviderName = "Frankfurter"
	DefaultProviderURL  = "https://frankfurter.dev/methodology/"
)

func main() {
	var cfg server.Config
	cfg.RegisterFlags(flag.CommandLine)
	apiURL := flag.String("api-url", DefaultAPIURL, "base URL of Frankfurter's API, version 2, such as that of a Frankfurter of your own")
	providers := flag.String("providers", "", "comma-separated keys of Frankfurter's providers or datasets to take the rates from, such as ECB (default: the blend of all)")
	providerName := flag.String("provider-name", DefaultProviderName, "the provider's name that the server shows next to the rates, at most 100 characters")
	providerURL := flag.String("provider-url", DefaultProviderURL, "an https page about the rates that the server links next to them; empty links none")
	timeout := flag.Duration("request-timeout", 10*time.Second, "timeout of each request to Frankfurter")
	flag.Parse()

	fatal := func(code int, err error) {
		fmt.Fprintln(os.Stderr, "my-exchange-rate-frankfurter:", err)
		os.Exit(code)
	}
	if err := exchangerate.CheckProvider(*providerName, *providerURL); err != nil {
		fatal(2, fmt.Errorf("-provider-name, -provider-url: %w", err))
	}
	keys := list(*providers)
	for _, k := range keys {
		if strings.ContainsAny(k, " /?#&") {
			fatal(2, fmt.Errorf("-providers: %q is not a key of a provider or dataset of Frankfurter, such as ECB or NBP.B", k))
		}
	}
	client, err := NewClient(*apiURL, strings.Join(keys, ","), *timeout, slog.Default())
	if err != nil {
		fatal(2, err)
	}
	if len(keys) > 0 {
		fmt.Fprintf(os.Stderr, "my-exchange-rate-frankfurter: %s, providers %s\n", *apiURL, strings.Join(keys, ","))
	} else {
		fmt.Fprintf(os.Stderr, "my-exchange-rate-frankfurter: %s, the blend of every provider\n", *apiURL)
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

// list splits a comma-separated flag, leaving out empty names.
func list(s string) []string {
	var out []string
	for v := range strings.SplitSeq(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}
