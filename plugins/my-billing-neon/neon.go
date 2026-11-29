package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultAPIURL is the base of Neon's API.
const DefaultAPIURL = "https://console.neon.tech/api/v2"

// dailyWindow is how far back Neon keeps daily consumption.
const dailyWindow = 60 * 24 * time.Hour

// pageLimit is the most projects Neon returns per page; a variable for the tests.
var pageLimit = 100

// maxBody bounds an answer of Neon.
const maxBody = 32 << 20

// The metrics the plugin asks for, each priced by Rates. The AI Gateway's are left out: they are paid from prepaid
// credits, not billed.
const (
	metricCompute         = "compute_unit_seconds"
	metricRootStorage     = "root_branch_bytes_month"
	metricChildStorage    = "child_branch_bytes_month"
	metricInstantRestore  = "instant_restore_bytes_month"
	metricSnapshots       = "snapshot_storage_bytes_month"
	metricPublicTransfer  = "public_network_transfer_bytes"
	metricPrivateTransfer = "private_network_transfer_bytes"
	metricExtraBranches   = "extra_branches_month"
	metricFnActive        = "functions_active_capacity_microseconds"
	metricFnWaiting       = "functions_waiting_capacity_microseconds"
	metricFnInvocations   = "functions_invocations"
	metricObjectStorage   = "object_storage_bytes_month"
	metricObjectTransfer  = "object_storage_network_transfer_bytes"
)

var metrics = []string{
	metricCompute, metricRootStorage, metricChildStorage, metricInstantRestore, metricSnapshots,
	metricPublicTransfer, metricPrivateTransfer, metricExtraBranches, metricFnActive, metricFnWaiting,
	metricFnInvocations, metricObjectStorage, metricObjectTransfer,
}

// Day is the consumption of one project on one UTC day.
type Day struct {
	Project string
	// Plan is Neon's period_plan, such as "launch" or "scale".
	Plan string
	// Date is the day, at 00:00 UTC.
	Date time.Time
	// Metrics holds the values by metric name; a metric left out is 0.
	Metrics map[string]*big.Rat
}

// APIError is an answer of Neon with a status other than 200.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("neon: HTTP %d: %s", e.Status, e.Message)
}

// ErrRequestCap says that the pages left need more requests than allowed.
var ErrRequestCap = errors.New("neon: more pages than the requests allowed")

// ErrInvalidResponse says that an answer of Neon is not usable.
var ErrInvalidResponse = errors.New("neon: the answer is not usable")

// Client reads the consumption of an organization of Neon.
type Client struct {
	BaseURL string
	APIKey  string
	OrgID   string
	// ProjectIDs, if any, limits the projects (at most 100).
	ProjectIDs []string
	HTTP       *http.Client
}

// Consumption returns the daily consumption of every project in [from, to), both at 00:00 UTC. It makes at most
// maxRequests requests, and returns how many it made, even with an error.
func (c *Client) Consumption(ctx context.Context, from, to time.Time, maxRequests int) ([]Day, int, error) {
	var days []Day
	requests := 0
	cursor := ""
	for {
		if requests >= maxRequests {
			return nil, requests, ErrRequestCap
		}
		requests++
		page, err := c.page(ctx, from, to, cursor)
		if err != nil {
			return nil, requests, err
		}
		for _, p := range page.Projects {
			for _, period := range p.Periods {
				for _, cons := range period.Consumption {
					d := Day{
						Project: p.ProjectID,
						Plan:    period.PeriodPlan,
						Date:    cons.TimeframeStart.UTC().Truncate(24 * time.Hour),
						Metrics: make(map[string]*big.Rat, len(cons.Metrics)),
					}
					for _, m := range cons.Metrics {
						v, ok := new(big.Rat).SetString(string(m.Value))
						if !ok || v.Sign() < 0 {
							return nil, requests, fmt.Errorf("%w: %s of %s is %q", ErrInvalidResponse, m.MetricName, p.ProjectID, m.Value)
						}
						if prev, ok := d.Metrics[m.MetricName]; ok {
							v.Add(v, prev)
						}
						d.Metrics[m.MetricName] = v
					}
					days = append(days, d)
				}
			}
		}
		if page.Pagination.Cursor == "" || len(page.Projects) < pageLimit {
			return days, requests, nil
		}
		cursor = page.Pagination.Cursor
	}
}

type consumptionPage struct {
	Projects []struct {
		ProjectID string `json:"project_id"`
		Periods   []struct {
			PeriodPlan  string `json:"period_plan"`
			Consumption []struct {
				TimeframeStart time.Time `json:"timeframe_start"`
				Metrics        []struct {
					MetricName string      `json:"metric_name"`
					Value      json.Number `json:"value"`
				} `json:"metrics"`
			} `json:"consumption"`
		} `json:"periods"`
	} `json:"projects"`
	Pagination struct {
		Cursor string `json:"cursor"`
	} `json:"pagination"`
}

func (c *Client) page(ctx context.Context, from, to time.Time, cursor string) (*consumptionPage, error) {
	q := url.Values{}
	q.Set("from", from.UTC().Format(time.RFC3339))
	q.Set("to", to.UTC().Format(time.RFC3339))
	q.Set("granularity", "daily")
	q.Set("org_id", c.OrgID)
	q.Set("metrics", strings.Join(metrics, ","))
	q.Set("limit", strconv.Itoa(pageLimit))
	if len(c.ProjectIDs) > 0 {
		q.Set("project_ids", strings.Join(c.ProjectIDs, ","))
	}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(c.BaseURL, "/")+"/consumption_history/v2/projects?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	req.Header.Set("Accept", "application/json")
	res, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		var e struct {
			Message string `json:"message"`
		}
		msg := strings.TrimSpace(string(body))
		if json.Unmarshal(body, &e) == nil && e.Message != "" {
			msg = e.Message
		}
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return nil, &APIError{Status: res.StatusCode, Message: msg}
	}
	if len(body) > maxBody {
		return nil, fmt.Errorf("%w: longer than %d bytes", ErrInvalidResponse, maxBody)
	}
	var page consumptionPage
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidResponse, err)
	}
	return &page, nil
}
