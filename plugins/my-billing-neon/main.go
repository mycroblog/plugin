// Command my-billing-neon is a billing plugin of mycroblog/my that imports the costs of an organization of Neon,
// priced from its daily consumption.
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
	apiKeyFile := flag.String("api-key-file", "", "file holding the Neon API key (default: the NEON_API_KEY environment variable)")
	orgID := flag.String("org-id", os.Getenv("NEON_ORG_ID"), "ID of the Neon organization, org-... (default: NEON_ORG_ID)")
	projectIDs := flag.String("project-ids", "", "comma-separated IDs of the projects to import, at most 100 (default: all of the organization's)")
	ratesFile := flag.String("rates-file", "", "JSON file of the prices of plans, in place of or beside the built-in ones")
	apiURL := flag.String("api-url", DefaultAPIURL, "base URL of Neon's API")
	finalAfter := flag.Duration("final-after", 48*time.Hour, "how long after the end of a month (UTC) its costs are final")
	timeout := flag.Duration("request-timeout", 30*time.Second, "timeout of each request to Neon")
	flag.Parse()

	fatal := func(code int, err error) {
		fmt.Fprintln(os.Stderr, "my-billing-neon:", err)
		os.Exit(code)
	}
	rates, err := LoadRates(*ratesFile)
	if err != nil {
		fatal(2, err)
	}
	apiKey := os.Getenv("NEON_API_KEY")
	if *apiKeyFile != "" {
		b, err := os.ReadFile(*apiKeyFile)
		if err != nil {
			fatal(2, err)
		}
		apiKey = strings.TrimSpace(string(b))
	}
	var ids []string
	for id := range strings.SplitSeq(*projectIDs, ",") {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) > pageLimit {
		fatal(2, fmt.Errorf("-project-ids: %d projects, more than %d", len(ids), pageLimit))
	}

	svc := &Service{Rates: rates, FinalAfter: *finalAfter, Now: time.Now, Logger: slog.Default()}
	switch {
	case apiKey != "" && *orgID != "":
		svc.Neon = &Client{BaseURL: *apiURL, APIKey: apiKey, OrgID: *orgID, ProjectIDs: ids, HTTP: &http.Client{Timeout: *timeout}}
		fmt.Fprintf(os.Stderr, "my-billing-neon: organization %s\n", *orgID)
	default:
		// It still starts, so that probe and `my plugin test` without --billed can check it.
		fmt.Fprintln(os.Stderr, "my-billing-neon: no API key or organization (-api-key-file or NEON_API_KEY, -org-id or NEON_ORG_ID): every fetch answers OUTCOME_PERMISSION")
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
