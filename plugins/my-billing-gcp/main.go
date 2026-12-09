// Command my-billing-gcp is a billing plugin of mycroblog/my that imports the costs of a Google Cloud billing account,
// from the Cloud Billing export to BigQuery or from the Pub/Sub notifications of its budgets.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // America/Los_Angeles, wherever the plugin runs

	pubsub "cloud.google.com/go/pubsub/v2/apiv1"
	"google.golang.org/api/bigquery/v2"
	"google.golang.org/api/option"

	"github.com/mycroblog/plugin/internal/probe"
	"github.com/mycroblog/plugin/internal/server"
)

// The methods of -method.
const (
	MethodBigQuery = "bigquery"
	MethodBudget   = "budget"
)

func main() {
	var cfg server.Config
	cfg.RegisterFlags(flag.CommandLine)
	method := flag.String("method", MethodBigQuery, "where the costs come from: bigquery (the Cloud Billing export) or budget (the Pub/Sub notifications of budgets)")
	table := flag.String("table", "", "the export's table, project.dataset.table: standard (gcp_billing_export_v1_...) or detailed usage cost (gcp_billing_export_resource_v1_...)")
	queryProject := flag.String("query-project", "", "the project that runs the query and pays for its bytes (default: the table's)")
	maxBytes := flag.Int64("max-bytes-billed", DefaultMaxBytesBilled, "the most bytes a query may bill; beyond, OUTCOME_BYTES_CAP")
	projects := flag.String("projects", "", "comma-separated IDs of the projects to import (project.id)")
	var labels []Label
	flag.Func("labels", "a label key=value that a row must carry (labels); repeat it for each", func(v string) error {
		k, val, ok := strings.Cut(v, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return fmt.Errorf("%q is not key=value, such as app=my", v)
		}
		labels = append(labels, Label{strings.TrimSpace(k), strings.TrimSpace(val)})
		return nil
	})
	var services, excludeServices []string
	flag.Func("services", "a service to import, by its name (service.description) or ID (service.id); repeat it for each", appendTo(&services))
	flag.Func("exclude-services", "a service to leave out, by its name or ID; repeat it for each", appendTo(&excludeServices))
	locations := flag.String("locations", "", "comma-separated locations to import: regions (location.region), or multi-regions and global (location.location)")
	where := flag.String("where", "", "a condition of your own, in standard SQL over the export's columns, ANDed with the others")
	whereFile := flag.String("where-file", "", "file holding the condition of -where")
	credits := flag.String("credits", CreditsSeparate, "the credits: separate (one credit line per service), net (in the lines of their rows), or exclude")
	excludeCreditTypes := flag.String("exclude-credit-types", "", "comma-separated types of credits to leave out (credits.type), such as PROMOTION,FREE_TIER")
	subscription := flag.String("budget-subscription", "", "with -method budget: the pull subscription of the budgets' topic, projects/.../subscriptions/...")
	provider := flag.String("provider", DefaultProvider, "the provider of every line, such as \"Google Cloud prod\"")
	suffix := flag.String("service-suffix", "", "appended to the name of every service, such as \" (prod)\"")
	maxRequests := flag.Int("max-requests-per-fetch", 20, "the most billed calls of a fetch, below the server's max_requests; 0 for the server's alone")
	flag.Parse()

	fatal := func(code int, err error) {
		fmt.Fprintln(os.Stderr, "my-billing-gcp:", err)
		os.Exit(code)
	}
	set := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { set[f.Name] = true })

	loc, err := time.LoadLocation(pacific)
	if err != nil {
		fatal(2, err)
	}
	if strings.TrimSpace(*provider) == "" {
		fatal(2, errors.New("-provider is empty"))
	}
	if err := checkName(*provider, maxProviderLen); err != nil {
		fatal(2, fmt.Errorf("-provider: %w", err))
	}
	if err := checkName(*suffix, maxServiceLen-1); err != nil {
		fatal(2, fmt.Errorf("-service-suffix: %w", err))
	}
	if *maxRequests < 0 {
		fatal(2, errors.New("-max-requests-per-fetch is negative"))
	}
	svc := &Service{Provider: *provider, ServiceSuffix: *suffix, MaxRequests: *maxRequests, Location: loc, Now: time.Now, Logger: slog.Default()}

	switch *method {
	case MethodBigQuery:
		if set["budget-subscription"] {
			fatal(2, errors.New("-budget-subscription is for -method budget"))
		}
		q := Query{
			Projects: splitList(*projects), Labels: labels, Services: services, ExcludeServices: excludeServices,
			Locations: splitList(*locations), Credits: *credits,
		}
		for _, t := range splitList(*excludeCreditTypes) {
			q.ExcludeCreditTypes = append(q.ExcludeCreditTypes, strings.ToUpper(t))
		}
		for _, p := range q.Projects {
			if err := CheckProject(p); err != nil {
				fatal(2, fmt.Errorf("-projects: %w", err))
			}
		}
		if !slices.Contains([]string{CreditsSeparate, CreditsNet, CreditsExclude}, q.Credits) {
			fatal(2, fmt.Errorf("-credits %q is not separate, net, or exclude", q.Credits))
		}
		if q.Credits == CreditsExclude && len(q.ExcludeCreditTypes) > 0 {
			fatal(2, errors.New("-exclude-credit-types with -credits exclude, which leaves every credit out"))
		}
		if q.Where, err = loadWhere(*where, *whereFile); err != nil {
			fatal(2, err)
		}
		if *maxBytes <= 0 {
			fatal(2, errors.New("-max-bytes-billed is not positive"))
		}
		if *table == "" {
			// It still starts, so that probe and `my plugin test` without --billed can check it.
			fmt.Fprintln(os.Stderr, "my-billing-gcp: no -table: every fetch answers OUTCOME_PERMISSION")
			break
		}
		if q.Table, err = ParseTable(*table); err != nil {
			fatal(2, fmt.Errorf("-table: %w", err))
		}
		project := cmp.Or(strings.TrimSpace(*queryProject), q.Table.Project)
		if err := CheckProject(project); err != nil {
			fatal(2, fmt.Errorf("-query-project: %w", err))
		}
		svc.Connect = func(context.Context) (Source, error) {
			// The client outlives the fetch that makes it, so it does not take its context. The calls are not
			// retried: a call that fails ends the fetch, and the server retries what it may.
			bq, err := bigquery.NewService(context.Background(), option.WithScopes(bigquery.BigqueryScope))
			if err != nil {
				return nil, err
			}
			return &BigQuery{Jobs: bq.Jobs, QueryProject: project, MaxBytesBilled: *maxBytes, Query: q, Location: loc}, nil
		}
		fmt.Fprintf(os.Stderr, "my-billing-gcp: the export %s, queried in %s\n", q.Table, project)
	case MethodBudget:
		for _, f := range []string{"table", "query-project", "max-bytes-billed", "projects", "labels", "services", "exclude-services", "locations", "where", "where-file", "credits", "exclude-credit-types"} {
			if set[f] {
				fatal(2, fmt.Errorf("-%s is for -method bigquery: a budget's scope chooses its costs", f))
			}
		}
		sub := strings.TrimSpace(*subscription)
		if sub == "" {
			fmt.Fprintln(os.Stderr, "my-billing-gcp: no -budget-subscription: every fetch answers OUTCOME_PERMISSION")
			break
		}
		if err := CheckSubscription(sub); err != nil {
			fatal(2, fmt.Errorf("-budget-subscription: %w", err))
		}
		svc.Connect = func(context.Context) (Source, error) {
			c, err := pubsub.NewSubscriptionAdminClient(context.Background())
			if err != nil {
				return nil, err
			}
			return &Budget{Client: c, Subscription: sub, Location: loc}, nil
		}
		fmt.Fprintf(os.Stderr, "my-billing-gcp: the budget notifications of %s\n", sub)
	default:
		fatal(2, fmt.Errorf("-method %q is not bigquery or budget", *method))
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

// appendTo returns the setter of a repeated flag.
func appendTo(list *[]string) func(string) error {
	return func(v string) error {
		if v = strings.TrimSpace(v); v == "" {
			return errors.New("empty")
		}
		*list = append(*list, v)
		return nil
	}
}

// splitList splits a comma-separated list, dropping the blanks and the repeats.
func splitList(v string) []string {
	var out []string
	for s := range strings.SplitSeq(v, ",") {
		if s = strings.TrimSpace(s); s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// loadWhere returns the condition of -where or -where-file. It refuses a ;, so that the condition stays one
// expression of the one statement.
func loadWhere(where, file string) (string, error) {
	if where != "" && file != "" {
		return "", errors.New("-where and -where-file: give one")
	}
	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("-where-file: %w", err)
		}
		where = string(b)
	}
	where = strings.TrimSpace(where)
	if strings.Contains(where, ";") {
		return "", errors.New("-where: a condition holds no ;, which would end the statement")
	}
	return where, nil
}
