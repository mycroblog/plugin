// Command my-billing-mux is a billing plugin of mycroblog/my that returns the lines of several billing plugins as one,
// so that the server, which has one plugin source, imports the costs of them all.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/mycroblog/plugin/internal/probe"
	"github.com/mycroblog/plugin/internal/server"
)

func main() {
	var cfg server.Config
	cfg.RegisterFlags(flag.CommandLine)
	configFile := flag.String("config-file", os.Getenv("MY_BILLING_MUX_CONFIG"), "JSON file of the upstream billing plugins (default: MY_BILLING_MUX_CONFIG)")
	flag.Parse()

	fatal := func(code int, err error) {
		fmt.Fprintln(os.Stderr, "my-billing-mux:", err)
		os.Exit(code)
	}
	svc := &Service{Logger: slog.Default()}
	if *configFile == "" {
		// It still starts, so that probe and `my plugin test` without --billed can check it.
		fmt.Fprintln(os.Stderr, "my-billing-mux: no -config-file or MY_BILLING_MUX_CONFIG: every fetch answers OUTCOME_NOT_ENABLED")
	} else {
		c, err := LoadConfig(*configFile)
		if err != nil {
			fatal(2, err)
		}
		for i, uc := range c.Upstreams {
			u, err := Dial(uc)
			if err != nil {
				fatal(2, fmt.Errorf("upstreams[%d] (%s): %w", i, uc.Address, err))
			}
			svc.Upstreams = append(svc.Upstreams, u)
			fmt.Fprintf(os.Stderr, "my-billing-mux: upstream %s at %s\n", u.Provider, u.Address)
		}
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
