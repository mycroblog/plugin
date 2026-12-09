package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"github.com/googleapis/gax-go/v2"
	"github.com/googleapis/gax-go/v2/apierror"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	billingv1 "github.com/mycroblog/plugin/gen/my/plugin/billing/v1"
)

// maxMessages is the most messages of a pull, and of ack IDs of a call: the most Pub/Sub takes.
const maxMessages = 1000

// pullWait is how long a pull waits for messages before the subscription counts as read through; a variable for the
// tests.
var pullWait = 5 * time.Second

// subscriptionRe is the full name of a subscription: projects/{project}/subscriptions/{id}, the ID of 3 to 255
// letters, digits, and -_.~+%, starting with a letter and not with goog.
var subscriptionRe = regexp.MustCompile(`^projects/([a-z][a-z0-9.:-]{4,61}[a-z0-9])/subscriptions/([A-Za-z][A-Za-z0-9._~+%-]{2,254})$`)

// CheckSubscription accepts the full name of a Pub/Sub subscription.
func CheckSubscription(v string) error {
	m := subscriptionRe.FindStringSubmatch(v)
	if m == nil || strings.HasPrefix(m[2], "goog") {
		return fmt.Errorf("%q is not the full name of a Pub/Sub subscription, such as projects/my-project/subscriptions/my-billing-budget", v)
	}
	return CheckProject(m[1])
}

// Subscriber is the part of Pub/Sub's SubscriptionAdminClient that Budget calls.
type Subscriber interface {
	Pull(ctx context.Context, req *pubsubpb.PullRequest, opts ...gax.CallOption) (*pubsubpb.PullResponse, error)
	Acknowledge(ctx context.Context, req *pubsubpb.AcknowledgeRequest, opts ...gax.CallOption) error
	ModifyAckDeadline(ctx context.Context, req *pubsubpb.ModifyAckDeadlineRequest, opts ...gax.CallOption) error
}

// Budget is the Source of the Pub/Sub notifications of monthly budgets of Cloud Billing. A notification carries a
// budget's cost so far in its period (costAmount) and the start of the period (costIntervalStart), so a month of a
// budget is one line: the service is the budget's display name, the charge type usage.
//
// The notifications are cumulative and come several times a day, duplicated and out of order. A fetch pulls until a
// pull brings nothing new, and takes, for each budget and month, the notification published last. It acknowledges
// the notifications that a later one of the same budget and month replaces, and those of the months before the ones
// asked for; it hands the latest of each month asked for back unacknowledged (a deadline of 0), so the next fetch
// reads it again. Each Pull is a request; the Acknowledge and ModifyAckDeadline calls at the end are not counted.
type Budget struct {
	Client       Subscriber
	Subscription string
	Location     *time.Location
}

// noRetry turns off the retries of the client library, so that every call is one request.
var noRetry = gax.WithRetry(func() gax.Retryer { return nil })

// notification is a budget notification of a month.
type notification struct {
	id        string
	budget    string // billingAccountId/budgetId
	name      string
	month     time.Time
	amount    string
	currency  string
	published time.Time
}

func (s *Budget) Fetch(ctx context.Context, months []time.Time, today time.Time, maxRequests int) (Result, error) {
	var res Result
	type held struct {
		ackID string
		msg   *pubsubpb.PubsubMessage
	}
	pulled := map[string]*held{}
	var order []string
	// fail hands every message back but those of ack, best effort: a message left alone comes back after its ack
	// deadline.
	fail := func(err error, ack []string) (Result, error) {
		var acks, nacks []string
		for _, id := range order {
			if slices.Contains(ack, id) {
				acks = append(acks, pulled[id].ackID)
			} else {
				nacks = append(nacks, pulled[id].ackID)
			}
		}
		_ = s.settle(context.WithoutCancel(ctx), acks, nacks)
		return Result{Requests: res.Requests}, err
	}
	for {
		if res.Requests >= maxRequests {
			return fail(errRequestCap(res.Requests), nil)
		}
		res.Requests++
		msgs, err := s.pull(ctx)
		if err != nil {
			return fail(err, nil)
		}
		fresh := 0
		for _, rm := range msgs {
			m := rm.GetMessage()
			if m == nil {
				continue
			}
			if h, ok := pulled[m.GetMessageId()]; ok {
				h.ackID = rm.GetAckId() // a redelivery: only its latest ack ID is valid
				continue
			}
			pulled[m.GetMessageId()] = &held{rm.GetAckId(), m}
			order = append(order, m.GetMessageId())
			fresh++
		}
		if fresh == 0 {
			break
		}
	}

	notes := make([]notification, 0, len(order))
	var malformed []string
	var firstErr error
	for _, id := range order {
		n, err := s.parse(pulled[id].msg)
		if err != nil {
			// Acknowledged, so that it does not fail the next fetches.
			malformed = append(malformed, id)
			firstErr = cmp.Or(firstErr, err)
			continue
		}
		notes = append(notes, n)
	}
	if firstErr != nil {
		return fail(firstErr, malformed)
	}

	type key struct {
		budget string
		month  time.Time
	}
	latest := map[key]notification{}
	for _, n := range notes {
		k := key{n.budget, n.month}
		if cur, ok := latest[k]; !ok || n.published.After(cur.published) || n.published.Equal(cur.published) && n.id > cur.id {
			latest[k] = n
		}
	}
	var acks, nacks []string
	for _, n := range notes {
		if latest[key{n.budget, n.month}].id == n.id && !n.month.Before(months[0]) {
			nacks = append(nacks, pulled[n.id].ackID)
		} else {
			acks = append(acks, pulled[n.id].ackID)
		}
	}

	type nameKey struct {
		name  string
		month time.Time
	}
	names := map[nameKey]string{}
	for k, n := range latest {
		if !slices.ContainsFunc(months, k.month.Equal) {
			continue
		}
		if other, ok := names[nameKey{n.name, k.month}]; ok && other != k.budget {
			return fail(invalid("pubsub: the budgets %s and %s have the same name %q", other, k.budget, n.name), nil)
		}
		names[nameKey{n.name, k.month}] = k.budget
		res.Lines = append(res.Lines, Line{
			Month: k.month, Service: n.name, Charge: billingv1.ChargeType_CHARGE_TYPE_USAGE, Category: billingv1.Category_CATEGORY_OTHER,
			Amount: n.amount, Currency: n.currency, Through: through(k.month, dateOf(n.published, s.Location), today),
		})
	}
	if err := s.settle(ctx, acks, nacks); err != nil {
		return Result{Requests: res.Requests}, err
	}
	return res, nil
}

// pull makes one Pull, which waits up to pullWait for a message; a pull that the wait ends brings nothing.
func (s *Budget) pull(ctx context.Context) ([]*pubsubpb.ReceivedMessage, error) {
	pullCtx, cancel := context.WithTimeout(ctx, pullWait)
	defer cancel()
	res, err := s.Client.Pull(pullCtx, &pubsubpb.PullRequest{Subscription: s.Subscription, MaxMessages: maxMessages}, noRetry)
	if err != nil {
		if ctx.Err() == nil && (errors.Is(err, context.DeadlineExceeded) || status.Code(err) == codes.DeadlineExceeded) {
			return nil, nil
		}
		return nil, classifyPubSub(err)
	}
	return res.GetReceivedMessages(), nil
}

// settle acknowledges acks, and hands nacks back to the subscription.
func (s *Budget) settle(ctx context.Context, acks, nacks []string) error {
	for c := range slices.Chunk(acks, maxMessages) {
		if err := s.Client.Acknowledge(ctx, &pubsubpb.AcknowledgeRequest{Subscription: s.Subscription, AckIds: c}, noRetry); err != nil {
			return classifyPubSub(err)
		}
	}
	for c := range slices.Chunk(nacks, maxMessages) {
		if err := s.Client.ModifyAckDeadline(ctx, &pubsubpb.ModifyAckDeadlineRequest{Subscription: s.Subscription, AckIds: c, AckDeadlineSeconds: 0}, noRetry); err != nil {
			return classifyPubSub(err)
		}
	}
	return nil
}

// budgetData is the JSON of a budget notification (schema version 1.0).
type budgetData struct {
	BudgetDisplayName string      `json:"budgetDisplayName"`
	CostAmount        json.Number `json:"costAmount"`
	CostIntervalStart string      `json:"costIntervalStart"`
	CurrencyCode      string      `json:"currencyCode"`
}

// parse reads a notification of a monthly budget, whose periods start at midnight, Pacific time.
func (s *Budget) parse(m *pubsubpb.PubsubMessage) (notification, error) {
	id := m.GetMessageId()
	attrs := m.GetAttributes()
	if attrs["budgetId"] == "" {
		return notification{}, invalid("pubsub: message %s is not a budget notification: no budgetId", id)
	}
	var d budgetData
	dec := json.NewDecoder(bytes.NewReader(m.GetData()))
	dec.UseNumber()
	if err := dec.Decode(&d); err != nil {
		return notification{}, invalid("pubsub: budget notification %s: %v", id, err)
	}
	n := notification{
		id: id, budget: attrs["billingAccountId"] + "/" + attrs["budgetId"], name: strings.TrimSpace(d.BudgetDisplayName),
		amount: d.CostAmount.String(), currency: d.CurrencyCode, published: m.GetPublishTime().AsTime(),
	}
	if n.name == "" {
		n.name = attrs["budgetId"]
	}
	start, err := time.Parse(time.RFC3339, d.CostIntervalStart)
	if err != nil {
		return notification{}, invalid("pubsub: budget notification %s: costIntervalStart %q", id, d.CostIntervalStart)
	}
	start = start.In(s.Location)
	if start.Day() != 1 || start.Hour() != 0 || start.Minute() != 0 || start.Second() != 0 {
		return notification{}, invalid("pubsub: budget notification %s: the period starts at %s, not on the first of a month in Pacific time: the budget is not monthly", id, start.Format(time.RFC3339))
	}
	n.month = time.Date(start.Year(), start.Month(), 1, 0, 0, 0, 0, time.UTC)
	if !decimalRe.MatchString(n.amount) {
		return notification{}, invalid("pubsub: budget notification %s: costAmount %q", id, n.amount)
	}
	if !currencyRe.MatchString(n.currency) {
		return notification{}, invalid("pubsub: budget notification %s: currencyCode %q", id, n.currency)
	}
	return n, nil
}

// classifyPubSub maps an error of the Pub/Sub API to its outcome, by its gRPC code.
func classifyPubSub(err error) error {
	reason := ""
	var ae *apierror.APIError
	if errors.As(err, &ae) {
		reason = ae.Reason()
	}
	msg := status.Convert(err).Message()
	wrapped := fmt.Errorf("pubsub: %w", err)
	switch status.Code(err) {
	case codes.PermissionDenied, codes.Unauthenticated:
		if reason == "SERVICE_DISABLED" || strings.Contains(msg, "has not been used in project") || strings.Contains(msg, "it is disabled") {
			return failure(billingv1.Outcome_OUTCOME_NOT_ENABLED, wrapped)
		}
		return failure(billingv1.Outcome_OUTCOME_PERMISSION, wrapped)
	case codes.NotFound:
		return failure(billingv1.Outcome_OUTCOME_NOT_FOUND, wrapped)
	case codes.ResourceExhausted:
		return failure(billingv1.Outcome_OUTCOME_THROTTLED, wrapped)
	case codes.Unavailable, codes.Internal, codes.DeadlineExceeded, codes.Aborted, codes.Canceled:
		return failure(billingv1.Outcome_OUTCOME_UNAVAILABLE, wrapped)
	case codes.Unknown:
		// Also an error without a status: the token could not be had, or the request could not be sent.
		return classifyAuth(wrapped)
	}
	return failure(billingv1.Outcome_OUTCOME_INVALID_RESPONSE, wrapped)
}
