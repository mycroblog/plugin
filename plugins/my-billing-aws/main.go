// Command my-billing-aws is a billing plugin of mycroblog/my that imports the costs of an AWS account from Cost
// Explorer (GetCostAndUsage).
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

// listFlag is a flag that may be given several times.
type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, " ") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

func main() {
	var cfg server.Config
	cfg.RegisterFlags(flag.CommandLine)
	var tags, costCategories listFlag
	flag.Var(&tags, "tags", "key=value[,value...]: only the costs of a cost allocation tag with one of the values; repeatable, ANDed")
	flag.Var(&costCategories, "cost-categories", "name=value[,value...]: only the costs of a cost category with one of the values; repeatable, ANDed")
	linkedAccounts := flag.String("linked-accounts", "", "comma-separated 12-digit IDs of the member accounts to import (default: every cost the credentials see)")
	regions := flag.String("regions", "", "comma-separated regions to import, such as us-east-1,global")
	services := flag.String("services", "", "comma-separated services to import, as Cost Explorer names them")
	excludeServices := flag.String("exclude-services", "", "comma-separated services to leave out")
	excludeRecordTypes := flag.String("exclude-record-types", "", "comma-separated record types to leave out, such as Credit,Tax")
	filterFile := flag.String("filter-file", "", "JSON file of a Cost Explorer Expression, ANDed with the other conditions")
	metric := flag.String("metric", DefaultMetric, "cost metric of Cost Explorer")
	billingView := flag.String("billing-view-arn", "", "ARN of the billing view to read (default: the account's own costs)")
	roleARN := flag.String("role-arn", "", "ARN of an IAM role to assume, with the default credentials or -web-identity")
	externalID := flag.String("role-external-id", "", "external ID of -role-arn")
	webIdentity := flag.String("web-identity", "", "google: assume -role-arn with the Google ID token of the instance (Cloud Run)")
	provider := flag.String("provider", DefaultProvider, "provider of every line, such as \"AWS prod\"")
	serviceSuffix := flag.String("service-suffix", "", "appended to every service, such as \" (prod)\"")
	perDay := flag.Int("max-requests-per-day", 4, "requests to Cost Explorer per UTC day, at most")
	perMonth := flag.Int("max-requests-per-month", 120, "requests to Cost Explorer per UTC month, at most")
	stateFile := flag.String("state-file", "", "JSON file that counts the requests across restarts (default: counted in memory)")
	timeout := flag.Duration("request-timeout", 30*time.Second, "timeout of each request to AWS")
	flag.Parse()

	fatal := func(code int, err error) {
		fmt.Fprintln(os.Stderr, "my-billing-aws:", err)
		os.Exit(code)
	}
	if err := CheckMetric(*metric); err != nil {
		fatal(2, fmt.Errorf("-metric: %w", err))
	}
	if err := CheckProvider(*provider); err != nil {
		fatal(2, fmt.Errorf("-provider: %w", err))
	}
	if err := CheckServiceSuffix(*serviceSuffix); err != nil {
		fatal(2, fmt.Errorf("-service-suffix: %w", err))
	}
	if *billingView != "" {
		if err := CheckBillingViewARN(*billingView); err != nil {
			fatal(2, fmt.Errorf("-billing-view-arn: %w", err))
		}
	}
	if *roleARN != "" {
		if err := CheckRoleARN(*roleARN); err != nil {
			fatal(2, fmt.Errorf("-role-arn: %w", err))
		}
	} else if *externalID != "" || *webIdentity != "" {
		fatal(2, fmt.Errorf("-role-external-id and -web-identity need -role-arn"))
	}
	if *webIdentity != WebIdentityNone && *webIdentity != WebIdentityGoogle {
		fatal(2, fmt.Errorf("-web-identity: unknown %q; want google", *webIdentity))
	}
	if *webIdentity != WebIdentityNone && *externalID != "" {
		fatal(2, fmt.Errorf("-role-external-id goes with AssumeRole, not -web-identity"))
	}
	filters := Filters{
		LinkedAccounts: splitList(*linkedAccounts),
		Tags:           tags,
		Regions:        splitList(*regions),
		CostCategories: costCategories,
		Services:       splitList(*services),
	}
	if *filterFile != "" {
		e, err := LoadExpression(*filterFile)
		if err != nil {
			fatal(2, fmt.Errorf("-filter-file: %w", err))
		}
		filters.Expression = e
	}
	filter, err := filters.Build()
	if err != nil {
		fatal(2, err)
	}
	caps, err := LoadCaps(*perDay, *perMonth, *stateFile)
	if err != nil {
		fatal(2, err)
	}

	svc := &Service{
		Caps:          caps,
		Metric:        *metric,
		Filter:        filter,
		BillingView:   *billingView,
		Exclude:       Exclusions{Services: splitList(*excludeServices), RecordTypes: splitList(*excludeRecordTypes)},
		Provider:      *provider,
		ServiceSuffix: *serviceSuffix,
		Timeout:       *timeout,
		Now:           time.Now,
		Logger:        slog.Default(),
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	client, creds, err := NewCostExplorer(ctx, AWSOptions{RoleARN: *roleARN, RoleExternalID: *externalID, WebIdentity: *webIdentity})
	if err != nil {
		// It still starts, so that probe and `my plugin test` without --billed can check it.
		fmt.Fprintf(os.Stderr, "my-billing-aws: the AWS configuration cannot be read (%v): every fetch answers OUTCOME_PERMISSION\n", err)
	} else {
		svc.CE, svc.Credentials = client, creds
		how := "the default credentials"
		switch {
		case *webIdentity == WebIdentityGoogle:
			how = "the role " + *roleARN + " with the Google ID token of the instance"
		case *roleARN != "":
			how = "the role " + *roleARN
		}
		fmt.Fprintf(os.Stderr, "my-billing-aws: Cost Explorer with %s, metric %s, provider %q, at most %d requests a day and %d a month\n",
			how, *metric, *provider, *perDay, *perMonth)
	}

	mux := http.NewServeMux()
	mux.Handle(probe.NewHandler())
	mux.Handle(NewHandler(svc))

	if err := server.Run(ctx, cfg, mux); err != nil {
		fatal(1, err)
	}
}
