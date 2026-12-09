// Command my-billing-cloudflare is a billing plugin of mycroblog/my that imports the billable usage of a pay-as-you-go
// Cloudflare account: its daily usage charges, summed by product into UTC months.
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

	"github.com/mycroblog/plugin/internal/probe"
	"github.com/mycroblog/plugin/internal/server"
)

func main() {
	var cfg server.Config
	cfg.RegisterFlags(flag.CommandLine)
	tokenFile := flag.String("api-token-file", "", "file holding an API token of the account with Billing Read (default: the CLOUDFLARE_BILLING_API_TOKEN environment variable)")
	accountID := flag.String("account-id", os.Getenv("CLOUDFLARE_BILLING_ACCOUNT_ID"), "ID of the Cloudflare account, 32 hexadecimal digits (default: CLOUDFLARE_BILLING_ACCOUNT_ID)")
	products := flag.String("products", "", "comma-separated products (ServiceFamilyName) to import, such as R2,Workers (default: all)")
	excludeProducts := flag.String("exclude-products", "", "comma-separated products (ServiceFamilyName) to leave out")
	services := flag.String("services", "", "comma-separated services (ServiceName) to import (default: all)")
	excludeServices := flag.String("exclude-services", "", "comma-separated services (ServiceName) to leave out")
	zones := flag.String("zones", "", "comma-separated zones, by ID or name, to import; usage of no zone is then left out (default: all usage)")
	costField := flag.String("cost", "ContractedCost", "the cost field of the records: ContractedCost, BilledCost, EffectiveCost, or ListCost")
	provider := flag.String("provider", DefaultProvider, "the provider of every line; empty leaves it to the server's plugin_billing_provider")
	serviceSuffix := flag.String("service-suffix", "", `appended to the name of every line's service, such as " (prod)"`)
	apiURL := flag.String("api-url", DefaultAPIURL, "base URL of Cloudflare's API")
	finalAfter := flag.Duration("final-after", 48*time.Hour, "how long after a billing cycle ends a month whose last day it holds is final")
	timeout := flag.Duration("request-timeout", 30*time.Second, "timeout of each request to Cloudflare")
	flag.Parse()

	fatal := func(code int, err error) {
		fmt.Fprintln(os.Stderr, "my-billing-cloudflare:", err)
		os.Exit(code)
	}
	if _, ok := costFields[*costField]; !ok {
		fatal(2, fmt.Errorf("-cost %q is not ContractedCost, BilledCost, EffectiveCost, or ListCost", *costField))
	}
	if err := checkName(*provider, 100); err != nil {
		fatal(2, fmt.Errorf("-provider: %w", err))
	}
	if err := checkName(*serviceSuffix, 100); err != nil {
		fatal(2, fmt.Errorf("-service-suffix: %w", err))
	}
	if *accountID != "" && !accountIDPattern.MatchString(*accountID) {
		fatal(2, fmt.Errorf("-account-id %q is not 32 lowercase hexadecimal digits, from the account's overview in the dashboard", *accountID))
	}
	// Never CLOUDFLARE_API_TOKEN: Wrangler's and Terraform's token may edit DNS or Workers.
	token := os.Getenv("CLOUDFLARE_BILLING_API_TOKEN")
	if *tokenFile != "" {
		b, err := os.ReadFile(*tokenFile)
		if err != nil {
			fatal(2, err)
		}
		token = strings.TrimSpace(string(b))
	}

	svc := &Service{
		Filter: Filter{
			Products: list(*products), ExcludeProducts: list(*excludeProducts),
			Services: list(*services), ExcludeServices: list(*excludeServices),
			Zones: list(*zones),
		},
		Provider:      *provider,
		ServiceSuffix: *serviceSuffix,
		FinalAfter:    *finalAfter,
		Now:           time.Now,
		Logger:        slog.Default(),
	}
	switch {
	case token != "" && *accountID != "":
		client, err := NewClient(*apiURL, token, *accountID, *costField, *timeout)
		if err != nil {
			fatal(2, err)
		}
		svc.Cloudflare = client
		fmt.Fprintf(os.Stderr, "my-billing-cloudflare: account %s, %s\n", *accountID, *costField)
	default:
		// It still starts, so that probe and `my plugin test` without --billed can check it.
		fmt.Fprintln(os.Stderr, "my-billing-cloudflare: no API token or account (-api-token-file or CLOUDFLARE_BILLING_API_TOKEN, -account-id or CLOUDFLARE_BILLING_ACCOUNT_ID): every fetch answers OUTCOME_PERMISSION")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	mux := http.NewServeMux()
	mux.Handle(probe.NewHandler())
	mux.Handle(NewHandler(svc))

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
