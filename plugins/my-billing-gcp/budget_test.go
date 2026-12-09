package main

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	pubsub "cloud.google.com/go/pubsub/v2/apiv1"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/pubsub/v2/pstest"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"

	billingv1 "github.com/mycroblog/plugin/gen/my/plugin/billing/v1"
)

const (
	budgetTopic        = "projects/billing-project/topics/billing-budget"
	budgetSubscription = "projects/billing-project/subscriptions/my-billing-budget"
)

// published is when the fake publishes, in Los Angeles: November 20, 2026, the last day with data of the open month.
// pstest's clock stays there, so that the ack deadlines of the pulled messages do not pass during a test.
var published = time.Date(2026, 11, 20, 12, 0, 0, 0, la)

// fakeClock is pstest's clock: the publish time of the next message.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) set(t time.Time) { c.mu.Lock(); defer c.mu.Unlock(); c.t = t }

type fakePubSub struct {
	t     *testing.T
	srv   *pstest.Server
	clock *fakeClock
}

func newFakePubSub(t *testing.T, reactors ...pstest.ServerReactorOption) *fakePubSub {
	t.Helper()
	old := pullWait
	pullWait = 2 * time.Second // pstest answers an empty pull after 500 ms
	t.Cleanup(func() { pullWait = old })
	srv := pstest.NewServer(reactors...)
	t.Cleanup(func() { _ = srv.Close() })
	clock := &fakeClock{t: published}
	srv.SetTimeNowFunc(clock.now)
	ctx := context.Background()
	if _, err := srv.GServer.CreateTopic(ctx, &pubsubpb.Topic{Name: budgetTopic}); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.GServer.CreateSubscription(ctx, &pubsubpb.Subscription{Name: budgetSubscription, Topic: budgetTopic, AckDeadlineSeconds: 60}); err != nil {
		t.Fatal(err)
	}
	return &fakePubSub{t, srv, clock}
}

// source returns a Budget on the fake, through the client of Pub/Sub over gRPC.
func (f *fakePubSub) source() *Budget {
	c, err := pubsub.NewSubscriptionAdminClient(context.Background(), option.WithEndpoint(f.srv.Addr), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = c.Close() })
	return &Budget{Client: c, Subscription: budgetSubscription, Location: la}
}

// notify publishes a notification of a budget at the time at, of the month that starts at start (in Los Angeles).
func (f *fakePubSub) notify(budget, name, amount string, start, at time.Time) string {
	f.t.Helper()
	data, _ := json.Marshal(map[string]any{
		"budgetDisplayName": name, "costAmount": json.Number(amount), "costIntervalStart": start.UTC().Format(time.RFC3339),
		"budgetAmount": 100, "budgetAmountType": "SPECIFIED_AMOUNT", "currencyCode": "USD",
	})
	f.clock.set(at)
	return f.srv.Publish(budgetTopic, data, map[string]string{"billingAccountId": "012345-6789AB-CDEF01", "budgetId": budget, "schemaVersion": "1.0"})
}

func (f *fakePubSub) acks(id string) int { return f.srv.Message(id).Acks }

var (
	octStart = time.Date(2026, 10, 1, 0, 0, 0, 0, la)
	novStart = time.Date(2026, 11, 1, 0, 0, 0, 0, la)
	sepStart = time.Date(2026, 9, 1, 0, 0, 0, 0, la)
)

func TestBudgetFetch(t *testing.T) {
	f := newFakePubSub(t)
	sep := f.notify("b1", "Production", "40", sepStart, published.Add(-4*time.Minute))
	octOld := f.notify("b1", "Production", "90", octStart, published.Add(-3*time.Minute))
	octLast := f.notify("b1", "Production", "95.5", octStart, published.Add(-2*time.Minute))
	novLast := f.notify("b1", "Production", "12.34", novStart, published.Add(-time.Minute))
	f.notify("b1", "Production", "10", novStart, published.Add(-90*time.Second)) // out of order: an older one
	novOther := f.notify("b2", "Staging", "1", novStart, published)
	f.clock.set(published)

	// November 20 in Los Angeles: October is final.
	now := published.Add(time.Hour)
	s := newService(f.source(), now)
	s.ServiceSuffix = " (budget)"
	res := fetch(t, s, 10, "2026-10", "2026-11")
	if res.GetOutcome() != billingv1.Outcome_OUTCOME_OK || res.GetRequests() != 2 {
		t.Fatalf("got %v and %d requests, want OUTCOME_OK and 2 (one with the messages, one empty)", res.GetOutcome(), res.GetRequests())
	}
	got := byKey(res.GetLines())
	for k, want := range map[string]struct {
		amount string
		final  bool
		end    string
	}{
		"2026-10 Production (budget) CHARGE_TYPE_USAGE": {"95.5", true, "2026-10-31"},
		"2026-11 Production (budget) CHARGE_TYPE_USAGE": {"12.34", false, "2026-11-20"},
		"2026-11 Staging (budget) CHARGE_TYPE_USAGE":    {"1", false, "2026-11-20"},
	} {
		l := got[k]
		if l == nil {
			t.Errorf("%s: no line in %v", k, res.GetLines())
			continue
		}
		if l.GetAmount() != want.amount || l.GetFinal() != want.final || l.GetCoveredEnd() != want.end || l.GetCategory() != billingv1.Category_CATEGORY_OTHER || l.GetCurrency() != "USD" {
			t.Errorf("%s: %s final %v to %s %v; want %s final %v to %s, other", k, l.GetAmount(), l.GetFinal(), l.GetCoveredEnd(), l.GetCategory(), want.amount, want.final, want.end)
		}
	}
	if len(got) != 3 {
		t.Errorf("%d lines, want 3: %v", len(got), res.GetLines())
	}
	// Replaced notifications and those of a month before the ones asked for are acknowledged; the latest of a month
	// asked for is handed back.
	for id, want := range map[string]int{sep: 1, octOld: 1, octLast: 0, novLast: 0, novOther: 0} {
		if got := f.acks(id); got != want {
			t.Errorf("message %s: %d acks, want %d", id, got, want)
		}
	}

	// The next fetch reads the same notifications again, and returns the same lines.
	again := fetch(t, s, 10, "2026-10", "2026-11")
	if again.GetOutcome() != billingv1.Outcome_OUTCOME_OK || len(again.GetLines()) != 3 || byKey(again.GetLines())["2026-11 Production (budget) CHARGE_TYPE_USAGE"].GetAmount() != "12.34" {
		t.Errorf("the second fetch: %v, %v; want the same lines", again.GetOutcome(), again.GetLines())
	}

	// Once October is no longer asked for, its notification is acknowledged.
	fetch(t, s, 10, "2026-11")
	if f.acks(octLast) != 1 {
		t.Errorf("October's last notification: %d acks after a fetch of November, want 1", f.acks(octLast))
	}
}

func TestBudgetRequestCap(t *testing.T) {
	f := newFakePubSub(t)
	id := f.notify("b1", "Production", "1", novStart, published)
	res := fetch(t, newService(f.source(), published), 1, "2026-11")
	if res.GetOutcome() != billingv1.Outcome_OUTCOME_REQUEST_CAP || res.GetRequests() != 1 || len(res.GetLines()) != 0 {
		t.Errorf("got %v, %d requests, %d lines; want OUTCOME_REQUEST_CAP, 1, none", res.GetOutcome(), res.GetRequests(), len(res.GetLines()))
	}
	if f.acks(id) != 0 {
		t.Error("a fetch that failed acknowledged a notification")
	}
}

func TestBudgetInvalid(t *testing.T) {
	t.Run("not a budget notification", func(t *testing.T) {
		f := newFakePubSub(t)
		bad := f.srv.Publish(budgetTopic, []byte("hello"), nil)
		good := f.notify("b1", "Production", "1", novStart, published)
		s := newService(f.source(), published)
		if res := fetch(t, s, 10, "2026-11"); res.GetOutcome() != billingv1.Outcome_OUTCOME_INVALID_RESPONSE || res.GetRequests() != 2 {
			t.Errorf("got %v and %d requests, want OUTCOME_INVALID_RESPONSE and 2", res.GetOutcome(), res.GetRequests())
		}
		if f.acks(bad) != 1 || f.acks(good) != 0 {
			t.Errorf("acks: the bad message %d, the good one %d; want 1 and 0", f.acks(bad), f.acks(good))
		}
		// The bad message no longer fails the fetches.
		if res := fetch(t, s, 10, "2026-11"); res.GetOutcome() != billingv1.Outcome_OUTCOME_OK || len(res.GetLines()) != 1 {
			t.Errorf("the next fetch: %v with %d lines, want OUTCOME_OK and 1", res.GetOutcome(), len(res.GetLines()))
		}
	})
	t.Run("not monthly", func(t *testing.T) {
		f := newFakePubSub(t)
		f.notify("b1", "Production", "1", time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), published)
		if res := fetch(t, newService(f.source(), published), 10, "2026-11"); res.GetOutcome() != billingv1.Outcome_OUTCOME_INVALID_RESPONSE {
			t.Errorf("a period that starts at midnight UTC: %v, want OUTCOME_INVALID_RESPONSE", res.GetOutcome())
		}
	})
	t.Run("two budgets of one name", func(t *testing.T) {
		f := newFakePubSub(t)
		f.notify("b1", "Production", "1", novStart, published)
		f.notify("b2", "Production", "2", novStart, published)
		if res := fetch(t, newService(f.source(), published), 10, "2026-11"); res.GetOutcome() != billingv1.Outcome_OUTCOME_INVALID_RESPONSE {
			t.Errorf("got %v, want OUTCOME_INVALID_RESPONSE", res.GetOutcome())
		}
	})
}

func TestBudgetErrors(t *testing.T) {
	for code, want := range map[codes.Code]billingv1.Outcome{
		codes.PermissionDenied:  billingv1.Outcome_OUTCOME_PERMISSION,
		codes.Unauthenticated:   billingv1.Outcome_OUTCOME_PERMISSION,
		codes.NotFound:          billingv1.Outcome_OUTCOME_NOT_FOUND,
		codes.ResourceExhausted: billingv1.Outcome_OUTCOME_THROTTLED,
		codes.Unavailable:       billingv1.Outcome_OUTCOME_UNAVAILABLE,
		codes.InvalidArgument:   billingv1.Outcome_OUTCOME_INVALID_RESPONSE,
	} {
		f := newFakePubSub(t, pstest.WithErrorInjection("Pull", code, "injected"))
		if res := fetch(t, newService(f.source(), published), 10, "2026-11"); res.GetOutcome() != want || res.GetRequests() != 1 {
			t.Errorf("%v: %v and %d requests, want %v and 1", code, res.GetOutcome(), res.GetRequests(), want)
		}
	}
	f := newFakePubSub(t, pstest.WithErrorInjection("Pull", codes.PermissionDenied, "Cloud Pub/Sub API has not been used in project 123 before or it is disabled."))
	if res := fetch(t, newService(f.source(), published), 10, "2026-11"); res.GetOutcome() != billingv1.Outcome_OUTCOME_NOT_ENABLED {
		t.Errorf("a disabled API: %v, want OUTCOME_NOT_ENABLED", res.GetOutcome())
	}
}
