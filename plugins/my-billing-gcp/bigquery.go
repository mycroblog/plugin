package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/auth"
	"github.com/googleapis/gax-go/v2/apierror"
	"google.golang.org/api/bigquery/v2"
	"google.golang.org/api/googleapi"

	billingv1 "github.com/mycroblog/plugin/gen/my/plugin/billing/v1"
)

// DefaultMaxBytesBilled is the default of -max-bytes-billed: 1 GiB.
const DefaultMaxBytesBilled int64 = 1 << 30

// queryTimeout is how long jobs.query and jobs.getQueryResults wait for the job; maxPolls is how many times a fetch
// asks for the results of a job that has not completed. Variables for the tests.
var (
	queryTimeout = 20 * time.Second
	maxPolls     = 10
)

// The ways to take the credits of the export (-credits).
const (
	// CreditsSeparate makes the credits of a service one credit line of their own, as the server's adapter does.
	CreditsSeparate = "separate"
	// CreditsNet sums the credits of a row into the line of the row's charge type.
	CreditsNet = "net"
	// CreditsExclude leaves the credits out.
	CreditsExclude = "exclude"
)

// Label is a label key=value that a row must carry.
type Label struct{ Key, Value string }

// Query is what a fetch of the export asks for.
type Query struct {
	// Table is the standard or detailed usage cost export, project.dataset.table.
	Table Table
	// Projects, Services, ExcludeServices, and Locations keep the rows of their values, or drop them for
	// ExcludeServices, when not empty. Each label of Labels must be on the row.
	Projects        []string
	Labels          []Label
	Services        []string
	ExcludeServices []string
	Locations       []string
	// Where is the operator's own condition, in standard SQL, over the columns of the export.
	Where string
	// Credits is CreditsSeparate, CreditsNet, or CreditsExclude; ExcludeCreditTypes leaves the credits of these
	// credits.type out.
	Credits            string
	ExcludeCreditTypes []string
}

// BigQuery is the Source of the Cloud Billing export to BigQuery: one jobs.query per fetch, and the calls to wait for
// its job and to read the pages of its results, each a request.
type BigQuery struct {
	Jobs           *bigquery.JobsService
	QueryProject   string
	MaxBytesBilled int64
	Query          Query
	Location       *time.Location
}

// SQL is the standard SQL of a fetch: per invoice month, service, cost type, and currency, the sums of the costs and
// of the credits, as NUMERIC to avoid the error of FLOAT64 and as STRING to read them without a float, and the end of
// the last usage, in microseconds. Every value is a query parameter; the table is checked by ParseTable, and Where is
// the operator's.
func (q *Query) SQL() string {
	var b strings.Builder
	b.WriteString("SELECT invoice.month AS invoice_month, service.description AS service, cost_type, currency,\n")
	b.WriteString("  CAST(SUM(CAST(cost AS NUMERIC)) AS STRING) AS cost,\n")
	switch {
	case q.Credits == CreditsExclude:
		b.WriteString("  '0' AS credits,\n")
	case len(q.ExcludeCreditTypes) > 0:
		// A credit without a type is kept: NULL NOT IN would drop it.
		b.WriteString("  CAST(SUM(IFNULL((SELECT SUM(CAST(c.amount AS NUMERIC)) FROM UNNEST(credits) AS c WHERE IFNULL(c.type, '') NOT IN UNNEST(@exclude_credit_types)), 0)) AS STRING) AS credits,\n")
	default:
		b.WriteString("  CAST(SUM(IFNULL((SELECT SUM(CAST(c.amount AS NUMERIC)) FROM UNNEST(credits) AS c), 0)) AS STRING) AS credits,\n")
	}
	b.WriteString("  CAST(UNIX_MICROS(MAX(usage_end_time)) AS STRING) AS usage_end\n")
	b.WriteString("FROM `" + q.Table.String() + "`\n")
	b.WriteString("WHERE invoice.month IN UNNEST(@months)\n")
	if len(q.Projects) > 0 {
		b.WriteString("  AND project.id IN UNNEST(@projects)\n")
	}
	for i := range q.Labels {
		fmt.Fprintf(&b, "  AND EXISTS (SELECT 1 FROM UNNEST(labels) AS l WHERE l.key = @label_key_%d AND l.value = @label_value_%d)\n", i, i)
	}
	if len(q.Services) > 0 {
		b.WriteString("  AND (service.description IN UNNEST(@services) OR service.id IN UNNEST(@services))\n")
	}
	if len(q.ExcludeServices) > 0 {
		b.WriteString("  AND IFNULL(service.description, '') NOT IN UNNEST(@exclude_services) AND IFNULL(service.id, '') NOT IN UNNEST(@exclude_services)\n")
	}
	if len(q.Locations) > 0 {
		// location.region is empty for a multi-region or global usage, whose location.location names it.
		b.WriteString("  AND (location.region IN UNNEST(@locations) OR location.location IN UNNEST(@locations))\n")
	}
	if q.Where != "" {
		// On lines of their own, so that a -- comment of the condition ends with its line.
		b.WriteString("  AND (\n" + q.Where + "\n  )\n")
	}
	b.WriteString("GROUP BY invoice_month, service, cost_type, currency\n")
	b.WriteString("ORDER BY invoice_month, service, cost_type, currency")
	return b.String()
}

// Parameters are the query parameters of SQL for the months.
func (q *Query) Parameters(months []time.Time) []*bigquery.QueryParameter {
	invoiceMonths := make([]string, len(months))
	for i, m := range months {
		invoiceMonths[i] = m.Format("200601")
	}
	params := []*bigquery.QueryParameter{stringArray("months", invoiceMonths)}
	if len(q.Projects) > 0 {
		params = append(params, stringArray("projects", q.Projects))
	}
	for i, l := range q.Labels {
		params = append(params, stringParam(fmt.Sprintf("label_key_%d", i), l.Key), stringParam(fmt.Sprintf("label_value_%d", i), l.Value))
	}
	if len(q.Services) > 0 {
		params = append(params, stringArray("services", q.Services))
	}
	if len(q.ExcludeServices) > 0 {
		params = append(params, stringArray("exclude_services", q.ExcludeServices))
	}
	if len(q.Locations) > 0 {
		params = append(params, stringArray("locations", q.Locations))
	}
	if q.Credits != CreditsExclude && len(q.ExcludeCreditTypes) > 0 {
		params = append(params, stringArray("exclude_credit_types", q.ExcludeCreditTypes))
	}
	return params
}

func stringArray(name string, values []string) *bigquery.QueryParameter {
	vs := make([]*bigquery.QueryParameterValue, len(values))
	for i, v := range values {
		vs[i] = &bigquery.QueryParameterValue{Value: v, ForceSendFields: []string{"Value"}}
	}
	return &bigquery.QueryParameter{
		Name:           name,
		ParameterType:  &bigquery.QueryParameterType{Type: "ARRAY", ArrayType: &bigquery.QueryParameterType{Type: "STRING"}},
		ParameterValue: &bigquery.QueryParameterValue{ArrayValues: vs},
	}
}

func stringParam(name, value string) *bigquery.QueryParameter {
	return &bigquery.QueryParameter{
		Name:           name,
		ParameterType:  &bigquery.QueryParameterType{Type: "STRING"},
		ParameterValue: &bigquery.QueryParameterValue{Value: value, ForceSendFields: []string{"Value"}},
	}
}

// Fetch runs the query of the months, with maximumBytesBilled, and reads the pages of its results, counting each call
// and stopping rather than make one beyond maxRequests.
func (s *BigQuery) Fetch(ctx context.Context, months []time.Time, today time.Time, maxRequests int) (Result, error) {
	var res Result
	call := func(do func() error) error {
		if res.Requests >= maxRequests {
			return errRequestCap(res.Requests)
		}
		res.Requests++
		if err := do(); err != nil {
			return classify(err)
		}
		return nil
	}
	fail := func(err error) (Result, error) {
		return Result{Requests: res.Requests, BytesBilled: res.BytesBilled}, err
	}

	req := &bigquery.QueryRequest{
		Query:              s.Query.SQL(),
		UseLegacySql:       new(bool),
		ParameterMode:      "NAMED",
		QueryParameters:    s.Query.Parameters(months),
		MaximumBytesBilled: s.MaxBytesBilled,
		TimeoutMs:          queryTimeout.Milliseconds(),
	}
	var first *bigquery.QueryResponse
	if err := call(func() (err error) {
		first, err = s.Jobs.Query(s.QueryProject, req).Context(ctx).Do()
		return err
	}); err != nil {
		return fail(err)
	}
	res.BytesBilled = first.TotalBytesBilled
	rows, token, complete, job := first.Rows, first.PageToken, first.JobComplete, first.JobReference
	for polls := 0; !complete; polls++ {
		if job == nil || job.JobId == "" {
			return fail(invalid("bigquery: a query that has not completed, without a job"))
		}
		if polls >= maxPolls {
			return fail(failure(billingv1.Outcome_OUTCOME_UNAVAILABLE, fmt.Errorf("bigquery: the job %s did not complete", job.JobId)))
		}
		var page *bigquery.GetQueryResultsResponse
		if err := call(func() (err error) {
			page, err = s.results(job, "").Context(ctx).Do()
			return err
		}); err != nil {
			return fail(err)
		}
		rows, token, complete = page.Rows, page.PageToken, page.JobComplete
		if complete {
			// jobs.query answered before the job completed: its bytes billed are in the job's statistics.
			var j *bigquery.Job
			if err := call(func() (err error) {
				get := s.Jobs.Get(cmp.Or(job.ProjectId, s.QueryProject), job.JobId)
				if job.Location != "" {
					get = get.Location(job.Location)
				}
				j, err = get.Context(ctx).Do()
				return err
			}); err != nil {
				return fail(err)
			}
			if j.Statistics != nil && j.Statistics.Query != nil {
				res.BytesBilled = j.Statistics.Query.TotalBytesBilled
			}
		}
	}

	acc := newAccumulator(months, s.Query.Credits, s.Location)
	for {
		if err := acc.add(rows); err != nil {
			return fail(err)
		}
		if token == "" {
			break
		}
		if job == nil || job.JobId == "" {
			return fail(invalid("bigquery: a page token without a job"))
		}
		var page *bigquery.GetQueryResultsResponse
		if err := call(func() (err error) {
			page, err = s.results(job, token).Context(ctx).Do()
			return err
		}); err != nil {
			return fail(err)
		}
		rows, token = page.Rows, page.PageToken
	}
	res.Lines = acc.lines(today)
	return res, nil
}

func (s *BigQuery) results(job *bigquery.JobReference, token string) *bigquery.JobsGetQueryResultsCall {
	call := s.Jobs.GetQueryResults(cmp.Or(job.ProjectId, s.QueryProject), job.JobId).TimeoutMs(queryTimeout.Milliseconds())
	if job.Location != "" {
		call = call.Location(job.Location)
	}
	if token != "" {
		call = call.PageToken(token)
	}
	return call
}

// classify maps an error of the BigQuery API to its outcome, by its HTTP status and the reasons of BigQuery's error
// messages (cloud.google.com/bigquery/docs/error-messages).
func classify(err error) error {
	var api *googleapi.Error
	if errors.As(err, &api) {
		reasons := make([]string, 0, len(api.Errors)+1)
		for _, e := range api.Errors {
			reasons = append(reasons, e.Reason)
		}
		var ae *apierror.APIError
		if errors.As(err, &ae) && ae.Reason() != "" {
			reasons = append(reasons, ae.Reason())
		}
		has := func(rs ...string) bool {
			return slices.ContainsFunc(rs, func(r string) bool { return slices.Contains(reasons, r) })
		}
		o := billingv1.Outcome_OUTCOME_INVALID_RESPONSE
		switch {
		case has("bytesBilledLimitExceeded"):
			o = billingv1.Outcome_OUTCOME_BYTES_CAP
		case has("rateLimitExceeded", "quotaExceeded") || api.Code == http.StatusTooManyRequests:
			o = billingv1.Outcome_OUTCOME_THROTTLED
		case has("accessNotConfigured", "SERVICE_DISABLED", "billingNotEnabled", "projectDisabled"):
			o = billingv1.Outcome_OUTCOME_NOT_ENABLED
		case api.Code == http.StatusUnauthorized || api.Code == http.StatusForbidden:
			o = billingv1.Outcome_OUTCOME_PERMISSION
		case api.Code == http.StatusNotFound || has("notFound"):
			o = billingv1.Outcome_OUTCOME_NOT_FOUND
		case api.Code >= 500 || has("backendError", "internalError", "jobBackendError", "jobInternalError"):
			// jobBackendError and jobInternalError come with 400, but BigQuery says to retry them.
			o = billingv1.Outcome_OUTCOME_UNAVAILABLE
		}
		return failure(o, fmt.Errorf("bigquery: %w", err))
	}
	return classifyAuth(fmt.Errorf("bigquery: %w", err))
}

// classifyAuth maps an error of getting a token: one that the token endpoint refused is OUTCOME_PERMISSION, others
// (the network, the metadata server) OUTCOME_UNAVAILABLE.
func classifyAuth(err error) error {
	var ae *auth.Error
	if errors.As(err, &ae) && ae.Response != nil && ae.Response.StatusCode >= 400 && ae.Response.StatusCode < 500 {
		return failure(billingv1.Outcome_OUTCOME_PERMISSION, err)
	}
	return failure(billingv1.Outcome_OUTCOME_UNAVAILABLE, err)
}

// accumulator sums the rows of the results by month, service, and charge type: several cost types map to one charge
// type, and the credits go where -credits says.
type accumulator struct {
	months   []time.Time
	credits  string
	loc      *time.Location
	sums     map[lineKey]*lineSum
	currency map[time.Time]string
	usageEnd map[time.Time]int64
}

type lineKey struct {
	month   time.Time
	service string
	charge  billingv1.ChargeType
}

type lineSum struct {
	amount *big.Rat
	scale  int
}

func newAccumulator(months []time.Time, credits string, loc *time.Location) *accumulator {
	return &accumulator{
		months: months, credits: credits, loc: loc, sums: map[lineKey]*lineSum{},
		currency: map[time.Time]string{}, usageEnd: map[time.Time]int64{},
	}
}

// columns is the number of columns of the results of SQL.
const columns = 7

var (
	currencyRe = regexp.MustCompile(`^[A-Z]{3}$`)
	decimalRe  = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)
)

func (a *accumulator) add(rows []*bigquery.TableRow) error {
	for _, row := range rows {
		if row == nil || len(row.F) != columns {
			return invalid("bigquery: a row that is not of %d columns", columns)
		}
		var v [columns]string
		for i, c := range row.F {
			if c == nil || c.V == nil {
				continue
			}
			s, ok := c.V.(string)
			if !ok {
				return invalid("bigquery: column %d is %T, not a string", i, c.V)
			}
			v[i] = s
		}
		month, err := time.Parse("200601", v[0])
		if err != nil || !slices.ContainsFunc(a.months, month.Equal) {
			return invalid("bigquery: a row of the invoice month %q, which was not asked for", v[0])
		}
		service := strings.TrimSpace(v[1])
		if service == "" {
			return invalid("bigquery: a row of %s without a service", v[0])
		}
		currency := v[3]
		if !currencyRe.MatchString(currency) {
			return invalid("bigquery: %s %s: currency %q", v[0], service, currency)
		}
		if c, ok := a.currency[month]; ok && c != currency {
			return invalid("bigquery: %s mixes the currencies %s and %s", v[0], c, currency)
		}
		a.currency[month] = currency
		if v[6] != "" {
			micros, err := strconv.ParseInt(v[6], 10, 64)
			if err != nil {
				return invalid("bigquery: %s %s: usage end %q", v[0], service, v[6])
			}
			a.usageEnd[month] = max(a.usageEnd[month], micros)
		}
		charge := chargeOf(v[2])
		if err := a.sum(lineKey{month, service, charge}, cmp.Or(v[4], "0")); err != nil {
			return err
		}
		switch a.credits {
		case CreditsSeparate:
			err = a.sum(lineKey{month, service, billingv1.ChargeType_CHARGE_TYPE_CREDIT}, cmp.Or(v[5], "0"))
		case CreditsNet:
			err = a.sum(lineKey{month, service, charge}, cmp.Or(v[5], "0"))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (a *accumulator) sum(k lineKey, raw string) error {
	if !decimalRe.MatchString(raw) {
		return invalid("bigquery: %s %s %s: amount %q", k.month.Format("2006-01"), k.service, k.charge, raw)
	}
	r, _ := new(big.Rat).SetString(raw)
	s := a.sums[k]
	if s == nil {
		s = &lineSum{amount: new(big.Rat)}
		a.sums[k] = s
	}
	s.amount.Add(s.amount, r)
	if _, frac, ok := strings.Cut(raw, "."); ok {
		s.scale = max(s.scale, len(frac))
	}
	return nil
}

// lines returns the sums that are not 0. An open month has data through the Pacific day of the end of its last usage,
// an end at midnight belonging to the day before.
func (a *accumulator) lines(today time.Time) []Line {
	out := make([]Line, 0, len(a.sums))
	for k, s := range a.sums {
		if s.amount.Sign() == 0 {
			continue
		}
		var last time.Time
		if micros, ok := a.usageEnd[k.month]; ok {
			last = dateOf(time.UnixMicro(micros-1), a.loc)
		}
		out = append(out, Line{
			Month: k.month, Service: k.service, Charge: k.charge,
			// The sum of decimals of at most scale fraction digits has at most scale: exact.
			Amount: s.amount.FloatString(s.scale), Currency: a.currency[k.month],
			Through: through(k.month, last, today),
		})
	}
	return out
}

var (
	projectIDRe = regexp.MustCompile(`^([a-z][a-z0-9.-]*[a-z0-9]:)?[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
	datasetRe   = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
	tableRe     = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

// Table is a BigQuery table, project.dataset.table.
type Table struct{ Project, Dataset, Table string }

func (t Table) String() string { return t.Project + "." + t.Dataset + "." + t.Table }

// ParseTable parses project.dataset.table; the project may be domain-scoped (example.com:project).
func ParseTable(v string) (Table, error) {
	v = strings.TrimSpace(v)
	rest, table, ok1 := cutLast(v, ".")
	project, dataset, ok2 := cutLast(rest, ".")
	if !ok1 || !ok2 {
		return Table{}, fmt.Errorf("%q is not project.dataset.table, such as my-project.billing_export.gcp_billing_export_v1_012345_6789AB_CDEF01", v)
	}
	switch {
	case !projectIDRe.MatchString(project):
		return Table{}, fmt.Errorf("%q in %q is not the ID of a Google Cloud project", project, v)
	case !datasetRe.MatchString(dataset):
		return Table{}, fmt.Errorf("%q in %q is not the name of a BigQuery dataset", dataset, v)
	case !tableRe.MatchString(table):
		return Table{}, fmt.Errorf("%q in %q is not the name of a BigQuery table", table, v)
	}
	return Table{project, dataset, table}, nil
}

func cutLast(s, sep string) (before, after string, ok bool) {
	i := strings.LastIndex(s, sep)
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+len(sep):], true
}

// CheckProject accepts the ID of a Google Cloud project.
func CheckProject(v string) error {
	if !projectIDRe.MatchString(v) {
		return fmt.Errorf("%q is not the ID of a Google Cloud project, such as my-project", v)
	}
	return nil
}
