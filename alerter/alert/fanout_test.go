package alert_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/adx-mon/alerter/alert"
	"github.com/Azure/adx-mon/metrics"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
)

type timerCountingClock struct {
	*clocktesting.FakeClock
	timers atomic.Int32
}

func (c *timerCountingClock) NewTimer(d time.Duration) clock.Timer {
	t := c.FakeClock.NewTimer(d)
	c.timers.Add(1)
	return t
}

func metricValue(t *testing.T, m prometheus.Metric) float64 {
	t.Helper()
	var pb dto.Metric
	require.NoError(t, m.Write(&pb))
	if pb.Counter != nil {
		return pb.Counter.GetValue()
	}
	if pb.Gauge != nil {
		return pb.Gauge.GetValue()
	}
	return 0
}

func recvWithTimeout[T any](t *testing.T, ch <-chan T, desc string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out after 5s waiting for %s", desc)
		var zero T
		return zero
	}
}

func waitForRetryTimer(t *testing.T, fakeClock *clocktesting.FakeClock, epID string, wantRetryCount float64) {
	t.Helper()
	// OutcomeRetry is incremented only after sendOnce returns and stops its 60s per-request timer,
	// so HasWaiters() alongside OutcomeRetry == wantRetryCount uniquely observes the retry-backoff timer.
	require.Eventually(t, func() bool {
		return metricValue(t, metrics.NotificationsSentTotal.WithLabelValues(epID, alert.OutcomeRetry)) == wantRetryCount &&
			fakeClock.HasWaiters()
	}, 5*time.Second, time.Millisecond)
}

type senderFunc func(ctx context.Context, endpoint string, a alert.Alert) error

func (fn senderFunc) Create(ctx context.Context, endpoint string, a alert.Alert) error {
	return fn(ctx, endpoint, a)
}

func TestParseBaseEndpoint_ValidationJoiningAndDeduplication(t *testing.T) {
	t.Run("structural path join preserves query and commas and never strips /alerts", func(t *testing.T) {
		cases := []struct {
			raw     string
			wantURL string
		}{
			{
				raw:     "http://notifier:8080",
				wantURL: "http://notifier:8080/alerts",
			},
			{
				raw:     "http://notifier:8080/",
				wantURL: "http://notifier:8080/alerts",
			},
			{
				raw:     "https://receiver.example/team,prod?sig=abc&v=1,2",
				wantURL: "https://receiver.example/team,prod/alerts?sig=abc&v=1,2",
			},
			{
				raw:     "https://receiver.example/alerts",
				wantURL: "https://receiver.example/alerts/alerts",
			},
			{
				raw:     "https://user:secret@receiver.example:8443/v1/alerts?token=xyz",
				wantURL: "https://user:secret@receiver.example:8443/v1/alerts/alerts?token=xyz",
			},
			{
				raw:     "http://[::1]:9090/hook",
				wantURL: "http://[::1]:9090/hook/alerts",
			},
		}

		for _, tc := range cases {
			ep, err := alert.ParseBaseEndpoint(tc.raw)
			require.NoError(t, err, tc.raw)
			require.Equal(t, tc.wantURL, ep.URL)
			require.Regexp(t, `^webhook-[0-9a-f]{16}$`, ep.ID)
		}
	})

	t.Run("rejects invalid endpoints", func(t *testing.T) {
		badInputs := []string{
			"",
			"   ",
			"ftp://user:SECRET@bad.example/hook",
			"file:///etc/passwd",
			"http://",
			"https://:8080/path",
			"http://receiver.example:port/hook",
			"notifier:8080",
		}
		for _, bad := range badInputs {
			_, err := alert.ParseBaseEndpoint(bad)
			require.Error(t, err, "expected error for %q", bad)
		}
		_, err := alert.ParseBaseEndpoint("secret-scheme://example.org/path")
		require.EqualError(t, err, "notification endpoint scheme must be http or https")
	})

	t.Run("opaque IDs track normalized delivery URLs", func(t *testing.T) {
		a, err := alert.ParseBaseEndpoint("https://USER:SECRET@HOOK.example/path/?sig=one#fragment")
		require.NoError(t, err)
		b, err := alert.ParseBaseEndpoint("https://USER:SECRET@hook.example/path?sig=one")
		require.NoError(t, err)
		c, err := alert.ParseBaseEndpoint("https://USER:SECRET@hook.example/path?sig=two")
		require.NoError(t, err)
		require.Equal(t, a.ID, b.ID)
		require.NotEqual(t, a.ID, c.ID)
	})

	t.Run("deduplicates normalized endpoints in order", func(t *testing.T) {
		eps, err := alert.ResolveBaseEndpoints([]string{
			"http://a.example:8080",
			"https://b.example/hook?x=1",
			"http://A.EXAMPLE:8080/",
			"https://b.example/hook/?x=1",
			"http://c.example/alerts",
		})
		require.NoError(t, err)
		require.Len(t, eps, 3)
		require.Equal(t, "http://a.example:8080/alerts", eps[0].URL)
		require.Equal(t, "https://b.example/hook/alerts?x=1", eps[1].URL)
		require.Equal(t, "http://c.example/alerts/alerts", eps[2].URL)
	})
}

func TestClientAndFanout_Strict201AndStatusOnlyErrors(t *testing.T) {
	t.Run("non-201 non-5xx statuses fail permanently without leaking the body", func(t *testing.T) {
		for _, code := range []int{http.StatusOK, http.StatusNoContent, http.StatusBadRequest, http.StatusNotFound} {
			t.Run(fmt.Sprintf("status_%d", code), func(t *testing.T) {
				var hits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hits.Add(1)
					w.WriteHeader(code)
					if code != http.StatusNoContent {
						_, _ = w.Write([]byte(strings.Repeat("E", 64*1024)))
					}
				}))
				defer srv.Close()

				rawCli, err := alert.NewClient(5 * time.Second)
				require.NoError(t, err)
				rawErr := rawCli.Create(context.Background(), srv.URL+"/alerts", alert.Alert{
					Title:    "cap-test",
					Severity: 2,
					Source:   "ns/rule-cap",
				})
				require.Error(t, rawErr)
				var statusErr *alert.StatusError
				require.ErrorAs(t, rawErr, &statusErr)
				require.Equal(t, code, statusErr.StatusCode)
				require.False(t, statusErr.Retryable())
				require.EqualError(t, rawErr, fmt.Sprintf("write failed: HTTP %d", code))
				hits.Store(0)

				ns := "strict-ns"
				name := fmt.Sprintf("rule-%d", code)
				fc, err := alert.NewFanoutClient(
					[]string{srv.URL},
					alert.WithConcurrency(2),
					alert.WithBackoff(5*time.Millisecond, 20*time.Millisecond, 3),
				)
				require.NoError(t, err)
				epID := fc.EndpointIDs()[0]

				beforePerm := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonPermanentError))
				beforeRuleFail := metricValue(t, metrics.RuleNotificationFailuresTotal.WithLabelValues(ns, name, epID, alert.DropReasonPermanentError))

				require.NoError(t, fc.Open(context.Background()))
				require.NoError(t, fc.Create(context.Background(), "", alert.Alert{
					Title:    "non-201",
					Severity: 2,
					Source:   ns + "/" + name,
				}))
				require.NoError(t, fc.Close())

				// Must NOT retry on 200, 204, 400, 404: exact 1 attempt.
				require.Equal(t, int32(1), hits.Load())
				require.Equal(t, beforePerm+1, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonPermanentError)))
				require.Equal(t, beforeRuleFail+1, metricValue(t, metrics.RuleNotificationFailuresTotal.WithLabelValues(ns, name, epID, alert.DropReasonPermanentError)))
				require.Equal(t, float64(1), metricValue(t, metrics.NotificationUnhealthy.WithLabelValues(ns, name)))
			})
		}
	})

	t.Run("NotificationUnhealthy stays 1 while any endpoint fails and clears to 0 once all succeed with 201", func(t *testing.T) {
		var failB atomic.Bool
		failB.Store(true)

		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusCreated)
		}))
		defer srvA.Close()

		srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if failB.Load() {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
		}))
		defer srvB.Close()

		fc, err := alert.NewFanoutClient([]string{srvA.URL, srvB.URL}, alert.WithConcurrency(1))
		require.NoError(t, err)
		require.NoError(t, fc.Open(context.Background()))

		ns, name := "health-ns", "multi-ep-rule"
		require.NoError(t, fc.Create(context.Background(), "", alert.Alert{
			Title:    "first",
			Severity: 3,
			Source:   ns + "/" + name,
		}))
		require.Eventually(t, func() bool {
			return metricValue(t, metrics.NotificationUnhealthy.WithLabelValues(ns, name)) == 1
		}, 2*time.Second, 5*time.Millisecond)

		failB.Store(false)
		require.NoError(t, fc.Create(context.Background(), "", alert.Alert{
			Title:    "second",
			Severity: 3,
			Source:   ns + "/" + name,
		}))
		require.Eventually(t, func() bool {
			return metricValue(t, metrics.NotificationUnhealthy.WithLabelValues(ns, name)) == 0
		}, 2*time.Second, 5*time.Millisecond)

		require.NoError(t, fc.Close())
	})
}

func TestFanoutClient_RetriesWithExponentialBackoffJitterAnd5mTTL(t *testing.T) {
	t.Run("retries 5xx and timeout up to 3 retries with exponential backoff and jitter", func(t *testing.T) {
		fakeClock := clocktesting.NewFakeClock(time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC))
		var attempts atomic.Int32
		attemptReady := make(chan int32, 8)
		var jitterBases []time.Duration
		var jitterMu sync.Mutex

		sender := senderFunc(func(ctx context.Context, _ string, _ alert.Alert) error {
			n := attempts.Add(1)
			attemptReady <- n
			if n <= 3 {
				return &alert.StatusError{StatusCode: http.StatusServiceUnavailable}
			}
			return nil
		})

		fc, err := alert.NewFanoutClient(
			[]string{"http://retry.example:8080"},
			alert.WithSender(sender),
			alert.WithConcurrency(1),
			alert.WithClock(fakeClock),
			alert.WithJitter(func(base time.Duration) time.Duration {
				jitterMu.Lock()
				jitterBases = append(jitterBases, base)
				jitterMu.Unlock()
				return base
			}),
		)
		require.NoError(t, err)
		epID := fc.EndpointIDs()[0]
		beforeSuccess := metricValue(t, metrics.NotificationsSentTotal.WithLabelValues(epID, alert.OutcomeSuccess))
		beforeRetry := metricValue(t, metrics.NotificationsSentTotal.WithLabelValues(epID, alert.OutcomeRetry))

		require.NoError(t, fc.Open(context.Background()))
		require.NoError(t, fc.Create(context.Background(), "", alert.Alert{
			Title:    "transient-503",
			Severity: 2,
			Source:   "ns/retry-rule",
		}))

		require.Equal(t, int32(1), recvWithTimeout(t, attemptReady, "attempt 1"))
		for idx, step := range []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second} {
			waitForRetryTimer(t, fakeClock, epID, beforeRetry+float64(idx+1))
			fakeClock.Step(step)
			require.Equal(t, int32(idx+2), recvWithTimeout(t, attemptReady, fmt.Sprintf("attempt %d", idx+2)))
		}

		require.NoError(t, fc.Close())
		require.Equal(t, int32(4), attempts.Load())
		require.Equal(t, []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}, jitterBases)
		require.Equal(t, beforeSuccess+1, metricValue(t, metrics.NotificationsSentTotal.WithLabelValues(epID, alert.OutcomeSuccess)))
		require.Equal(t, beforeRetry+3, metricValue(t, metrics.NotificationsSentTotal.WithLabelValues(epID, alert.OutcomeRetry)))
	})

	t.Run("exhausts after max 3 retries (4 total attempts)", func(t *testing.T) {
		fakeClock := clocktesting.NewFakeClock(time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC))
		var attempts atomic.Int32
		attemptCh := make(chan int32, 8)

		sender := senderFunc(func(ctx context.Context, _ string, _ alert.Alert) error {
			n := attempts.Add(1)
			attemptCh <- n
			return errors.New("dial tcp: connection reset by peer")
		})

		fc, err := alert.NewFanoutClient(
			[]string{"http://exhaust.example:8080"},
			alert.WithSender(sender),
			alert.WithConcurrency(1),
			alert.WithClock(fakeClock),
			alert.WithJitter(func(base time.Duration) time.Duration { return base }),
		)
		require.NoError(t, err)
		epID := fc.EndpointIDs()[0]
		beforeExhausted := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonRetriesExhausted))
		beforeRetry := metricValue(t, metrics.NotificationsSentTotal.WithLabelValues(epID, alert.OutcomeRetry))

		require.NoError(t, fc.Open(context.Background()))
		require.NoError(t, fc.Create(context.Background(), "", alert.Alert{
			Title:    "always-fails",
			Severity: 2,
			Source:   "ns/exhaust-rule",
		}))

		require.Equal(t, int32(1), recvWithTimeout(t, attemptCh, "exhaust attempt 1"))
		for idx, step := range []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second} {
			waitForRetryTimer(t, fakeClock, epID, beforeRetry+float64(idx+1))
			fakeClock.Step(step)
			require.Equal(t, int32(idx+2), recvWithTimeout(t, attemptCh, fmt.Sprintf("exhaust attempt %d", idx+2)))
		}

		require.NoError(t, fc.Close())
		require.Equal(t, int32(4), attempts.Load())
		require.Equal(t, beforeExhausted+1, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonRetriesExhausted)))
	})

	t.Run("60s per-POST timeout retries and 5m TTL drops expired item at item deadline", func(t *testing.T) {
		fakeClock := clocktesting.NewFakeClock(time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC))
		var attempts atomic.Int32
		started := make(chan int32, 8)
		attempt3Done := make(chan struct{})

		// Each POST hangs until its attempt context expires.
		sender := senderFunc(func(ctx context.Context, _ string, _ alert.Alert) error {
			n := attempts.Add(1)
			started <- n
			<-ctx.Done()
			if n == 3 {
				close(attempt3Done)
			}
			return ctx.Err()
		})

		fc, err := alert.NewFanoutClient(
			[]string{"http://ttl.example:8080"},
			alert.WithSender(sender),
			alert.WithConcurrency(1),
			alert.WithClock(fakeClock),
			alert.WithMaxItemAge(2*alert.DefaultRequestTimeout+10*time.Second), // 2x request timeouts + 1.5s backoff leaves 8.5s remaining TTL on attempt 3
			alert.WithJitter(func(base time.Duration) time.Duration { return base }),
		)
		require.NoError(t, err)
		epID := fc.EndpointIDs()[0]
		beforeTTL := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonTTLExpired))
		beforeRetry := metricValue(t, metrics.NotificationsSentTotal.WithLabelValues(epID, alert.OutcomeRetry))

		require.NoError(t, fc.Open(context.Background()))
		require.NoError(t, fc.Create(context.Background(), "", alert.Alert{
			Title:    "slow-timeout",
			Severity: 2,
			Source:   "ns/ttl-rule",
		}))

		// Attempt 1 hangs until per-POST timeout (reqTimer is armed before sender.Create is entered)
		require.Equal(t, int32(1), recvWithTimeout(t, started, "ttl attempt 1"))
		require.Eventually(t, fakeClock.HasWaiters, 5*time.Second, time.Millisecond)
		fakeClock.Step(alert.DefaultRequestTimeout)
		waitForRetryTimer(t, fakeClock, epID, beforeRetry+1)
		fakeClock.Step(500 * time.Millisecond)

		// Attempt 2 hangs until per-POST timeout
		require.Equal(t, int32(2), recvWithTimeout(t, started, "ttl attempt 2"))
		require.Eventually(t, fakeClock.HasWaiters, 5*time.Second, time.Millisecond)
		fakeClock.Step(alert.DefaultRequestTimeout)
		waitForRetryTimer(t, fakeClock, epID, beforeRetry+2)
		fakeClock.Step(time.Second)

		// Attempt 3 starts with 8.5s remaining TTL (< DefaultRequestTimeout).
		require.Equal(t, int32(3), recvWithTimeout(t, started, "ttl attempt 3"))
		require.Eventually(t, fakeClock.HasWaiters, 5*time.Second, time.Millisecond)

		// With 500ms remaining before item.deadline, attempt 3 must still be running.
		fakeClock.Step(8 * time.Second)
		select {
		case <-attempt3Done:
			t.Fatal("attempt 3 cancelled before item.deadline")
		default:
		}
		require.Equal(t, beforeTTL, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonTTLExpired)))

		// Stepping the remaining 500ms to item.deadline cancels attempt 3 immediately without waiting for requestTimeout.
		fakeClock.Step(500 * time.Millisecond)
		recvWithTimeout(t, attempt3Done, "ttl attempt 3 cancelled at item.deadline")
		require.Eventually(t, func() bool {
			return metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonTTLExpired)) == beforeTTL+1
		}, 5*time.Second, time.Millisecond)

		require.NoError(t, fc.Close())
		require.Equal(t, int32(3), attempts.Load())
		require.Equal(t, beforeTTL+1, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonTTLExpired)))
	})
}

func TestFanoutClient_OverflowDropsOldestQueuedWithoutCancellingInFlight(t *testing.T) {
	t.Run("item limit drops oldest queued without cancelling in-flight POST", func(t *testing.T) {
		require.Equal(t, 256, alert.DefaultMaxQueueItems)

		inFlightStarted := make(chan struct{})
		releaseInFlight := make(chan struct{})
		var inFlightCancelled atomic.Bool

		var mu sync.Mutex
		var delivered []string

		sender := senderFunc(func(ctx context.Context, _ string, a alert.Alert) error {
			if a.Title == "alert-inflight" {
				close(inFlightStarted)
				select {
				case <-ctx.Done():
					inFlightCancelled.Store(true)
					return ctx.Err()
				case <-releaseInFlight:
				}
			}
			mu.Lock()
			delivered = append(delivered, a.Title)
			mu.Unlock()
			return nil
		})

		// Default queue bound: 256 queued items per endpoint.
		fc, err := alert.NewFanoutClient(
			[]string{"http://overflow-items.example:8080"},
			alert.WithSender(sender),
			alert.WithConcurrency(1),
		)
		require.NoError(t, err)
		epID := fc.EndpointIDs()[0]
		beforeOverflow := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonOverflow))

		require.NoError(t, fc.Open(context.Background()))

		// Pop alert-inflight into the only worker.
		require.NoError(t, fc.Create(context.Background(), "", alert.Alert{Title: "alert-inflight", Severity: 1, Source: "ns/r1"}))
		recvWithTimeout(t, inFlightStarted, "item overflow in-flight start")

		// Enqueue 257 items into the 256-item queue: queued-000 is evicted and alert-inflight is NOT cancelled.
		for i := range alert.DefaultMaxQueueItems + 1 {
			require.NoError(t, fc.Create(context.Background(), "", alert.Alert{Title: fmt.Sprintf("queued-%03d", i), Severity: 1, Source: "ns/r1"}))
		}
		require.Equal(t, float64(alert.DefaultMaxQueueItems), metricValue(t, metrics.EndpointQueueDepth.WithLabelValues(epID)))

		require.False(t, inFlightCancelled.Load())
		close(releaseInFlight)
		require.NoError(t, fc.Close())

		require.False(t, inFlightCancelled.Load())
		require.Len(t, delivered, alert.DefaultMaxQueueItems+1)
		require.Equal(t, "alert-inflight", delivered[0])
		require.Equal(t, "queued-001", delivered[1])
		require.Equal(t, "queued-256", delivered[len(delivered)-1])
		require.NotContains(t, delivered, "queued-000")
		require.Equal(t, beforeOverflow+1, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonOverflow)))
	})
}

func TestFanoutClient_TwoWaveBurstEvictsOnlyOnSlowReceiver(t *testing.T) {
	const (
		rowsPerRule = 25
		wave        = 10 * rowsPerRule // ten rules at the default 25-row cap
		workers     = alert.DefaultWorkersPerEndpoint
		queueBound  = 256
		evicted     = (wave - workers) + wave - queueBound // wave-1 items still queued plus wave 2, over the bound
	)
	require.Equal(t, queueBound, alert.DefaultMaxQueueItems)

	releaseSlow := make(chan struct{})
	releaseSlowOnce := sync.OnceFunc(func() { close(releaseSlow) })
	defer releaseSlowOnce()

	var slowInFlight atomic.Int32
	var mu sync.Mutex
	var fastTitles, slowTitles []string
	sender := senderFunc(func(_ context.Context, endpoint string, a alert.Alert) error {
		if strings.Contains(endpoint, "slow-receiver") {
			slowInFlight.Add(1)
			<-releaseSlow
			mu.Lock()
			slowTitles = append(slowTitles, a.Title)
			mu.Unlock()
			return nil
		}
		mu.Lock()
		fastTitles = append(fastTitles, a.Title)
		mu.Unlock()
		return nil
	})
	fastCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(fastTitles)
	}

	// Production defaults: 10 workers and 256 queued items per endpoint.
	fc, err := alert.NewFanoutClient(
		[]string{"http://fast-receiver.example:8080", "http://slow-receiver.example:8080"},
		alert.WithSender(sender),
	)
	require.NoError(t, err)
	fastID, slowID := fc.EndpointIDs()[0], fc.EndpointIDs()[1]
	beforeFastOverflow := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(fastID, alert.DropReasonOverflow))
	beforeSlowOverflow := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(slowID, alert.DropReasonOverflow))

	require.NoError(t, fc.Open(context.Background()))
	defer func() {
		releaseSlowOnce()
		_ = fc.Close()
	}()

	title := func(w, i int) string {
		return fmt.Sprintf("wave%d-rule%02d-row%02d", w, i/rowsPerRule, i%rowsPerRule)
	}
	sendWave := func(w int) {
		for i := range wave {
			require.NoError(t, fc.Create(context.Background(), "", alert.Alert{
				Title:    title(w, i),
				Severity: 2,
				Source:   fmt.Sprintf("burst/rule-%02d", i/rowsPerRule),
			}))
		}
	}

	// Wave 1 fits the bound on both endpoints. The slow receiver holds its workers on the first items
	// while the fast receiver delivers everything.
	sendWave(1)
	require.Eventually(t, func() bool {
		return fastCount() == wave &&
			slowInFlight.Load() == workers &&
			metricValue(t, metrics.EndpointQueueDepth.WithLabelValues(slowID)) == wave-workers
	}, 5*time.Second, time.Millisecond)

	// Wave 2 arrives while the slow receiver is still stuck: its oldest queued wave-1 items are evicted.
	sendWave(2)
	require.Eventually(t, func() bool { return fastCount() == 2*wave }, 5*time.Second, time.Millisecond)
	require.Equal(t, float64(queueBound), metricValue(t, metrics.EndpointQueueDepth.WithLabelValues(slowID)))
	require.Equal(t, beforeSlowOverflow+evicted, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(slowID, alert.DropReasonOverflow)))

	releaseSlowOnce()
	require.NoError(t, fc.Close())

	var wantFast, wantSlow []string
	for i := range wave {
		wantFast = append(wantFast, title(1, i))
		if i < workers || i >= workers+evicted {
			wantSlow = append(wantSlow, title(1, i))
		}
	}
	for i := range wave {
		wantFast = append(wantFast, title(2, i))
		wantSlow = append(wantSlow, title(2, i))
	}
	require.ElementsMatch(t, wantFast, fastTitles, "fast receiver must lose nothing")
	require.ElementsMatch(t, wantSlow, slowTitles, "slow receiver keeps its in-flight items and the newest queued ones")
	require.Equal(t, beforeFastOverflow, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(fastID, alert.DropReasonOverflow)))
}

func TestFanoutClient_AlertSizeCeiling(t *testing.T) {
	require.Equal(t, 200*1024, alert.DefaultMaxAlertBytes)

	var mu sync.Mutex
	var bodySizes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		bodySizes = append(bodySizes, len(body))
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	alertOfSize := func(title string, size int) alert.Alert {
		a := alert.Alert{Title: title, Severity: 2, Source: "ns/" + title}
		base, err := json.Marshal(a)
		require.NoError(t, err)
		a.Description = strings.Repeat("x", size-len(base))
		full, err := json.Marshal(a)
		require.NoError(t, err)
		require.Len(t, full, size)
		return a
	}

	fc, err := alert.NewFanoutClient([]string{srv.URL}, alert.WithConcurrency(1))
	require.NoError(t, err)
	epID := fc.EndpointIDs()[0]
	beforeOversized := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonOversized))
	beforeOverflow := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonOverflow))

	require.NoError(t, fc.Open(context.Background()))
	require.NoError(t, fc.Create(context.Background(), "", alertOfSize("at-ceiling", alert.DefaultMaxAlertBytes)))
	require.NoError(t, fc.Create(context.Background(), "", alertOfSize("over-ceiling", alert.DefaultMaxAlertBytes+1)))
	require.NoError(t, fc.Close())

	require.Equal(t, []int{alert.DefaultMaxAlertBytes}, bodySizes, "only the 200 KiB body is POSTed")
	require.Equal(t, beforeOversized+1, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonOversized)))
	require.Equal(t, beforeOverflow, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonOverflow)))
	require.Equal(t, float64(1), metricValue(t, metrics.NotificationUnhealthy.WithLabelValues("ns", "over-ceiling")))
}

func TestFanoutClient_FullQueueRejectsGeneratedNoticesWithoutCascadingEviction(t *testing.T) {
	blockerStarted := make(chan struct{})
	releaseBlocker := make(chan struct{})
	releaseBlockerOnce := sync.OnceFunc(func() { close(releaseBlocker) })
	defer releaseBlockerOnce()

	var mu sync.Mutex
	var delivered []string
	sender := senderFunc(func(_ context.Context, _ string, a alert.Alert) error {
		if a.Title == "blocker" {
			close(blockerStarted)
			<-releaseBlocker
			return nil
		}
		mu.Lock()
		delivered = append(delivered, a.Title)
		mu.Unlock()
		return nil
	})

	fc, err := alert.NewFanoutClient(
		[]string{"http://full-queue-notice.example:8080"},
		alert.WithSender(sender),
		alert.WithConcurrency(1),
		alert.WithMaxQueueItems(3),
	)
	require.NoError(t, err)
	epID := fc.EndpointIDs()[0]
	beforeOverflow := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonOverflow))

	require.NoError(t, fc.Open(t.Context()))
	defer func() {
		releaseBlockerOnce()
		_ = fc.Close()
	}()

	require.NoError(t, fc.Create(t.Context(), "", alert.Alert{Title: "blocker", Severity: 1, Source: "ns/blocker"}))
	recvWithTimeout(t, blockerStarted, "blocker started")

	var settledMu sync.Mutex
	settledByEval := make(map[uint64]alert.EvalDeliverySummary)
	onSettled := func(s alert.EvalDeliverySummary) {
		settledMu.Lock()
		settledByEval[s.EvalID] = s
		settledMu.Unlock()
	}

	// Fill all 3 queue slots with sealed row-capped evaluations that owe a summary when their row finishes/evicts.
	evalIDs := make([]uint64, 3)
	for i := range evalIDs {
		title := fmt.Sprintf("queued-%d", i+1)
		id := fc.BeginEvaluation(alert.EvalMeta{Namespace: "ns", Name: title, OnSettled: onSettled})
		evalIDs[i] = id
		require.NoError(t, fc.EnqueueEvaluation(t.Context(), id, alert.Alert{Title: title, Severity: 2, Source: "ns/" + title}))
		fc.SealEvaluation(id, true, []alert.SuppressedAlert{{Title: "extra", Severity: 2}}, 1, false)
	}

	// Enqueueing one new alert evicts queued-1. Its generated summary must be rejected on the full queue
	// rather than cascading to evict queued-2, queued-3, and the newly accepted alert.
	require.NoError(t, fc.Create(t.Context(), "", alert.Alert{Title: "new-alert", Severity: 2, Source: "ns/new"}))
	require.Equal(t, beforeOverflow+2, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonOverflow)),
		"evicted row and its rejected summary both count as overflow")

	releaseBlockerOnce()
	require.NoError(t, fc.Close())

	require.Equal(t, []string{
		"queued-2",
		"queued-3",
		"new-alert",
		"Alert ns/queued-2 has too many notifications in ",
		"Alert ns/queued-3 has too many notifications in ",
	}, delivered,
		"surviving rows and the newly accepted alert must not be evicted by cascading summaries; only queued-1's summary was rejected on the full queue")

	settledMu.Lock()
	defer settledMu.Unlock()
	require.Len(t, settledByEval, 3)
	require.Equal(t, alert.DropReasonOverflow, settledByEval[evalIDs[0]].Endpoints[0].FailureReason)
	require.Empty(t, settledByEval[evalIDs[1]].Endpoints[0].FailureReason)
	require.Empty(t, settledByEval[evalIDs[2]].Endpoints[0].FailureReason)
	require.Zero(t, fc.PendingEvaluations())
}

// TestFanoutClient_EvaluationSettlement checks the delivery outcome each endpoint reports for one
// evaluation, that OnSettled runs exactly once after every endpoint settled, and that no evaluation
// stays pending.
func TestFanoutClient_EvaluationSettlement(t *testing.T) {
	const healthyURL, testedURL = "http://settle-healthy.example:8080", "http://settle-tested.example:8080"
	isSummary := func(a alert.Alert) bool { return strings.HasPrefix(a.Source, "notification-failure/") }
	row := func(title string) alert.Alert {
		return alert.Alert{Title: title, Severity: 2, Source: "settle-ns/rule"}
	}
	oversized := row("oversized")
	oversized.Description = strings.Repeat("x", alert.DefaultMaxAlertBytes)
	badRequest := &alert.StatusError{StatusCode: http.StatusBadRequest}
	attempted := alert.EndpointDeliveryOutcome{Attempted: true}

	cases := []struct {
		name string
		// respond answers the tested endpoint; the healthy endpoint accepts everything.
		respond func(a alert.Alert) error
		rows    []alert.Alert
		notices []alert.Alert // enqueued after the rows as generated notices
		rowCap  bool          // seal as a Kusto row cap
		// wantHealthy and wantTested are the endpoints' outcomes without their EndpointID.
		wantHealthy alert.EndpointDeliveryOutcome
		wantTested  alert.EndpointDeliveryOutcome
		wantPosts   []string // titles the tested endpoint received, "summary" for the throttle summary
	}{
		{
			name:        "every endpoint delivers",
			rows:        []alert.Alert{row("r1"), row("r2")},
			wantHealthy: attempted,
			wantTested:  attempted,
			wantPosts:   []string{"r1", "r2"},
		},
		{
			name: "a permanent failure fails only that endpoint",
			respond: func(a alert.Alert) error {
				if a.Title == "r1" {
					return badRequest
				}
				return nil
			},
			rows:        []alert.Alert{row("r1"), row("r2")},
			wantHealthy: attempted,
			wantTested:  alert.EndpointDeliveryOutcome{Attempted: true, FailureReason: alert.DropReasonPermanentError},
			wantPosts:   []string{"r1", "r2"},
		},
		{
			name: "HTTP 429 on a row throttles that endpoint and sends one summary",
			respond: func(a alert.Alert) error {
				if isSummary(a) {
					return nil
				}
				return alert.ErrTooManyRequests
			},
			rows:        []alert.Alert{row("r1"), row("r2"), row("r3")},
			wantHealthy: attempted,
			wantTested:  alert.EndpointDeliveryOutcome{Attempted: true, Throttled: true},
			wantPosts:   []string{"r1", "summary"},
		},
		{
			name: "HTTP 429 on the row-cap summary throttles without a second summary",
			respond: func(a alert.Alert) error {
				if isSummary(a) {
					return alert.ErrTooManyRequests
				}
				return nil
			},
			rows:        []alert.Alert{row("r1")},
			rowCap:      true,
			wantHealthy: attempted,
			wantTested:  alert.EndpointDeliveryOutcome{Attempted: true, Throttled: true},
			wantPosts:   []string{"r1", "summary"},
		},
		{
			name: "a failed row-cap summary fails that endpoint",
			respond: func(a alert.Alert) error {
				if isSummary(a) {
					return badRequest
				}
				return nil
			},
			rows:        []alert.Alert{row("r1")},
			rowCap:      true,
			wantHealthy: attempted,
			wantTested:  alert.EndpointDeliveryOutcome{Attempted: true, FailureReason: alert.DropReasonPermanentError},
			wantPosts:   []string{"r1", "summary"},
		},
		{
			name: "a notice is delivered after its evaluation was throttled",
			respond: func(a alert.Alert) error {
				if a.Title == "r1" {
					return alert.ErrTooManyRequests
				}
				return nil
			},
			rows:        []alert.Alert{row("r1")},
			notices:     []alert.Alert{row("notice")},
			wantHealthy: attempted,
			wantTested:  alert.EndpointDeliveryOutcome{Attempted: true, Throttled: true},
			wantPosts:   []string{"r1", "notice", "summary"},
		},
		{
			name:        "an oversized-only evaluation fails every endpoint",
			rows:        []alert.Alert{oversized},
			wantHealthy: alert.EndpointDeliveryOutcome{Attempted: true, FailureReason: alert.DropReasonOversized},
			wantTested:  alert.EndpointDeliveryOutcome{Attempted: true, FailureReason: alert.DropReasonOversized},
		},
		{
			name: "an evaluation without rows attempts nothing",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var posts []string
			sender := senderFunc(func(_ context.Context, endpoint string, a alert.Alert) error {
				if !strings.HasPrefix(endpoint, testedURL) {
					return nil
				}
				mu.Lock()
				if isSummary(a) {
					posts = append(posts, "summary")
				} else {
					posts = append(posts, a.Title)
				}
				mu.Unlock()
				if tc.respond == nil {
					return nil
				}
				return tc.respond(a)
			})
			fc, err := alert.NewFanoutClient([]string{healthyURL, testedURL}, alert.WithSender(sender), alert.WithConcurrency(1))
			require.NoError(t, err)
			require.NoError(t, fc.Open(context.Background()))

			var settled []alert.EvalDeliverySummary
			evalID := fc.BeginEvaluation(alert.EvalMeta{Namespace: "settle-ns", Name: "rule", OnSettled: func(s alert.EvalDeliverySummary) {
				mu.Lock()
				settled = append(settled, s)
				mu.Unlock()
			}})
			for _, a := range tc.rows {
				require.NoError(t, fc.EnqueueEvaluation(context.Background(), evalID, a))
			}
			for _, a := range tc.notices {
				require.NoError(t, fc.EnqueueNotice(context.Background(), evalID, a))
			}
			if tc.rowCap {
				fc.SealEvaluation(evalID, true, []alert.SuppressedAlert{{Title: "capped", Severity: 2}}, 1, false)
			} else {
				fc.SealEvaluation(evalID, false, nil, 0, false)
			}
			require.NoError(t, fc.Close())

			require.Len(t, settled, 1, "OnSettled runs exactly once")
			require.Equal(t, evalID, settled[0].EvalID)
			require.False(t, settled[0].Aborted)
			ids := fc.EndpointIDs()
			wantHealthy, wantTested := tc.wantHealthy, tc.wantTested
			wantHealthy.EndpointID, wantTested.EndpointID = ids[0], ids[1]
			require.ElementsMatch(t, []alert.EndpointDeliveryOutcome{wantHealthy, wantTested}, settled[0].Endpoints)
			require.Equal(t, tc.wantPosts, posts)
			require.Zero(t, fc.PendingEvaluations())
		})
	}

	t.Run("an oversized row after HTTP 429 still fails as oversized", func(t *testing.T) {
		sender := senderFunc(func(_ context.Context, _ string, a alert.Alert) error {
			if isSummary(a) {
				return nil
			}
			return alert.ErrTooManyRequests
		})
		fc, err := alert.NewFanoutClient([]string{testedURL}, alert.WithSender(sender), alert.WithConcurrency(1))
		require.NoError(t, err)
		epID := fc.EndpointIDs()[0]
		throttledDrops := func() float64 {
			var pb dto.Metric
			_ = metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonThrottled).Write(&pb)
			return pb.GetCounter().GetValue()
		}
		before := throttledDrops()
		require.NoError(t, fc.Open(context.Background()))

		var settled []alert.EvalDeliverySummary
		evalID := fc.BeginEvaluation(alert.EvalMeta{Namespace: "settle-ns", Name: "rule", OnSettled: func(s alert.EvalDeliverySummary) {
			settled = append(settled, s)
		}})
		require.NoError(t, fc.EnqueueEvaluation(context.Background(), evalID, row("r1")))
		// The 429 on r1 is recorded after the endpoint is marked throttled for the evaluation.
		require.Eventually(t, func() bool { return throttledDrops() > before }, 5*time.Second, time.Millisecond)
		require.NoError(t, fc.EnqueueEvaluation(context.Background(), evalID, oversized))
		fc.SealEvaluation(evalID, false, nil, 0, false)
		require.NoError(t, fc.Close())

		require.Len(t, settled, 1)
		require.Equal(t, []alert.EndpointDeliveryOutcome{{EndpointID: epID, Attempted: true, Throttled: true, FailureReason: alert.DropReasonOversized}}, settled[0].Endpoints)
		require.Zero(t, fc.PendingEvaluations())
	})

	t.Run("an evaluation begun after Close settles at once with no endpoints", func(t *testing.T) {
		fc, err := alert.NewFanoutClient([]string{healthyURL}, alert.WithSender(senderFunc(func(context.Context, string, alert.Alert) error { return nil })))
		require.NoError(t, err)
		require.NoError(t, fc.Close())
		var settled []alert.EvalDeliverySummary
		fc.BeginEvaluation(alert.EvalMeta{OnSettled: func(s alert.EvalDeliverySummary) { settled = append(settled, s) }})
		require.Len(t, settled, 1)
		require.Empty(t, settled[0].Endpoints)
		require.Zero(t, fc.PendingEvaluations())
	})
}

func TestFanoutClient_SlowReceiver46sShutdownDrainAnd50sDeadline(t *testing.T) {
	t.Run("46s slow receiver drains cleanly during Close with 0 shutdown drops even after parent ctx cancels", func(t *testing.T) {
		fakeClock := clocktesting.NewFakeClock(time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC))
		inFlightStarted := make(chan struct{})
		releaseReceiver := make(chan struct{})
		var cancelledAt46s atomic.Bool
		var delivered atomic.Int32

		sender := senderFunc(func(ctx context.Context, _ string, a alert.Alert) error {
			if a.Title == "slow-1" {
				close(inFlightStarted)
				select {
				case <-ctx.Done():
					cancelledAt46s.Store(true)
					return ctx.Err()
				case <-releaseReceiver:
				}
			}
			delivered.Add(1)
			return nil
		})

		// Uses unmodified production defaults: DefaultDrainTimeout=65s, DefaultRequestTimeout=60s, DefaultMaxItemAge=5m.
		fc, err := alert.NewFanoutClient(
			[]string{"http://slow-drain-46s.example:8080"},
			alert.WithSender(sender),
			alert.WithConcurrency(1),
			alert.WithClock(fakeClock),
		)
		require.NoError(t, err)
		epID := fc.EndpointIDs()[0]
		beforeShutdownDrops := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonShutdown))

		parentCtx, parentCancel := context.WithCancel(context.Background())
		require.NoError(t, fc.Open(parentCtx))

		require.NoError(t, fc.Create(context.Background(), "", alert.Alert{Title: "slow-1", Severity: 2, Source: "ns/drain"}))
		require.NoError(t, fc.Create(context.Background(), "", alert.Alert{Title: "queued-2", Severity: 2, Source: "ns/drain"}))
		recvWithTimeout(t, inFlightStarted, "46s slow receiver start")

		// Simulate SIGTERM cancelling parent service context BEFORE Close drains
		parentCancel()

		closeDone := make(chan error, 1)
		go func() {
			closeDone <- fc.Close()
		}()

		// Wait until Close has armed its drain timer (observable via fc.Closed()),
		// then advance 46s (< DefaultRequestTimeout and < DefaultDrainTimeout).
		require.Eventually(t, fc.Closed, 5*time.Second, time.Millisecond)
		fakeClock.Step(46 * time.Second)

		select {
		case err := <-closeDone:
			t.Fatalf("Close returned prematurely at 46s while slow POST was still in flight: %v", err)
		default:
		}
		require.False(t, cancelledAt46s.Load(), "in-flight POST must not be cancelled at 46s")

		// Slow receiver responds 201 at t=46s; worker also drains queued-2 within remaining drain budget.
		close(releaseReceiver)
		require.NoError(t, recvWithTimeout(t, closeDone, "46s drain Close completion"))

		require.Equal(t, int32(2), delivered.Load())
		require.Equal(t, beforeShutdownDrops, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonShutdown)))
		require.Equal(t, float64(0), metricValue(t, metrics.EndpointQueueDepth.WithLabelValues(epID)))
	})

	t.Run("in-flight timeout retries and succeeds inside the default drain window", func(t *testing.T) {
		clk := &timerCountingClock{FakeClock: clocktesting.NewFakeClock(time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC))}
		firstStarted := make(chan struct{})
		var attempts atomic.Int32
		var delivered atomic.Int32

		sender := senderFunc(func(ctx context.Context, _ string, _ alert.Alert) error {
			if attempts.Add(1) == 1 {
				close(firstStarted)
				<-ctx.Done()
				return ctx.Err()
			}
			delivered.Add(1)
			return nil
		})

		fc, err := alert.NewFanoutClient(
			[]string{"http://retry-during-drain.example:8080"},
			alert.WithSender(sender),
			alert.WithConcurrency(1),
			alert.WithClock(clk),
			alert.WithJitter(func(base time.Duration) time.Duration { return base }),
		)
		require.NoError(t, err)
		epID := fc.EndpointIDs()[0]
		beforeShutdownDrops := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonShutdown))

		require.NoError(t, fc.Open(context.Background()))
		require.NoError(t, fc.Create(context.Background(), "", alert.Alert{Title: "retry-drain", Severity: 2, Source: "ns/retry-drain"}))
		recvWithTimeout(t, firstStarted, "first attempt started")

		closeDone := make(chan error, 1)
		go func() {
			closeDone <- fc.Close()
		}()
		require.Eventually(t, fc.Closed, 5*time.Second, time.Millisecond)

		// DefaultRequestTimeout (60s) fires before DefaultDrainTimeout (65s), so the retry completes cleanly.
		timersBeforeTimeout := clk.timers.Load()
		clk.Step(alert.DefaultRequestTimeout)
		require.Eventually(t, func() bool {
			return clk.timers.Load() > timersBeforeTimeout
		}, 5*time.Second, time.Millisecond)
		clk.Step(alert.DefaultInitialBackoff)

		require.NoError(t, recvWithTimeout(t, closeDone, "drain retry Close completion"))
		require.Equal(t, int32(2), attempts.Load())
		require.Equal(t, int32(1), delivered.Load())
		require.Equal(t, beforeShutdownDrops, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonShutdown)))
	})

	t.Run("an answer whose body is still being read at the drain deadline counts unless a retry would follow it", func(t *testing.T) {
		unavailable := &alert.StatusError{StatusCode: http.StatusServiceUnavailable}
		for _, tc := range []struct {
			earlier503s int
			answer      error
			want        alert.EndpointDeliveryOutcome
		}{
			{0, nil, alert.EndpointDeliveryOutcome{Attempted: true}},
			{0, &alert.StatusError{StatusCode: http.StatusBadRequest}, alert.EndpointDeliveryOutcome{Attempted: true, FailureReason: alert.DropReasonPermanentError}},
			{0, alert.ErrTooManyRequests, alert.EndpointDeliveryOutcome{Attempted: true, Throttled: true}},
			// The fourth attempt is the last one allowed, so its 503 exhausts the retries.
			{3, unavailable, alert.EndpointDeliveryOutcome{Attempted: true, FailureReason: alert.DropReasonRetriesExhausted}},
			// A 503 on an earlier attempt would be retried, and no retry runs after the deadline: a shutdown drop.
			{0, unavailable, alert.EndpointDeliveryOutcome{Attempted: true}},
		} {
			fakeClock := clocktesting.NewFakeClock(time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC))
			headers := make(chan struct{})
			var attempts atomic.Int32
			// The receiver's status line has arrived, and reading the rest of its response blocks until
			// the drain deadline cuts it off. The client then returns that status, as Client.Create does.
			sender := senderFunc(func(ctx context.Context, _ string, _ alert.Alert) error {
				if int(attempts.Add(1)) <= tc.earlier503s {
					return unavailable
				}
				close(headers)
				<-ctx.Done()
				return tc.answer
			})
			fc, err := alert.NewFanoutClient([]string{"http://slow-body.example:8080"}, alert.WithSender(sender), alert.WithConcurrency(1), alert.WithClock(fakeClock),
				alert.WithDrainTimeout(20*time.Second),
				alert.WithJitter(func(base time.Duration) time.Duration { return base }))
			require.NoError(t, err)
			epID := fc.EndpointIDs()[0]
			beforeRetry := metricValue(t, metrics.NotificationsSentTotal.WithLabelValues(epID, alert.OutcomeRetry))
			beforeSuccess := metricValue(t, metrics.NotificationsSentTotal.WithLabelValues(epID, alert.OutcomeSuccess))
			beforeShutdownDrops := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonShutdown))
			require.NoError(t, fc.Open(context.Background()))
			var settled []alert.EvalDeliverySummary
			evalID := fc.BeginEvaluation(alert.EvalMeta{Namespace: "ns", Name: "slow-body", OnSettled: func(s alert.EvalDeliverySummary) {
				settled = append(settled, s)
			}})
			require.NoError(t, fc.EnqueueEvaluation(context.Background(), evalID, alert.Alert{Title: "slow-body-1", Severity: 2, Source: "ns/slow-body"}))
			fc.SealEvaluation(evalID, false, nil, 0, false)
			for i := range tc.earlier503s {
				waitForRetryTimer(t, fakeClock, epID, beforeRetry+float64(i+1))
				fakeClock.Step(2 * time.Second) // covers each backoff: 500ms, 1s, then 2s
			}
			recvWithTimeout(t, headers, "status line received")

			closeDone := make(chan error, 1)
			go func() {
				closeDone <- fc.Close()
			}()
			require.Eventually(t, fc.Closed, 5*time.Second, time.Millisecond)
			fakeClock.Step(20 * time.Second)
			require.NoError(t, recvWithTimeout(t, closeDone, "drain Close completion"))

			tc.want.EndpointID = epID
			require.Len(t, settled, 1)
			require.Equal(t, []alert.EndpointDeliveryOutcome{tc.want}, settled[0].Endpoints)
			require.Equal(t, beforeRetry+float64(tc.earlier503s), metricValue(t, metrics.NotificationsSentTotal.WithLabelValues(epID, alert.OutcomeRetry)),
				"no retry is counted for the answer the deadline cut off")
			if tc.answer == nil {
				require.False(t, settled[0].Aborted)
				require.Equal(t, beforeSuccess+1, metricValue(t, metrics.NotificationsSentTotal.WithLabelValues(epID, alert.OutcomeSuccess)))
				require.Equal(t, beforeShutdownDrops, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonShutdown)))
			} else if tc.want == (alert.EndpointDeliveryOutcome{EndpointID: epID, Attempted: true}) {
				require.True(t, settled[0].Aborted)
				require.Equal(t, beforeShutdownDrops+1, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonShutdown)))
			}
		}
	})

	t.Run("an HTTP 429 during the drain still sends the summary of an evaluation shutdown cut off", func(t *testing.T) {
		fakeClock := clocktesting.NewFakeClock(time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC))
		inFlightStarted := make(chan struct{})
		answer := make(chan struct{})
		var summaries atomic.Int32
		sender := senderFunc(func(_ context.Context, _ string, a alert.Alert) error {
			if strings.HasPrefix(a.Source, "notification-failure/") {
				summaries.Add(1)
				return nil
			}
			close(inFlightStarted)
			<-answer
			return alert.ErrTooManyRequests
		})
		fc, err := alert.NewFanoutClient(
			[]string{"http://throttled-drain.example:8080"},
			alert.WithSender(sender),
			alert.WithConcurrency(1),
			alert.WithClock(fakeClock),
		)
		require.NoError(t, err)
		epID := fc.EndpointIDs()[0]
		require.NoError(t, fc.Open(context.Background()))

		var settled []alert.EvalDeliverySummary
		evalID := fc.BeginEvaluation(alert.EvalMeta{Namespace: "ns", Name: "throttled", OnSettled: func(s alert.EvalDeliverySummary) {
			settled = append(settled, s)
		}})
		require.NoError(t, fc.EnqueueEvaluation(context.Background(), evalID, alert.Alert{Title: "throttled-1", Severity: 2, Source: "ns/throttled"}))
		recvWithTimeout(t, inFlightStarted, "throttled receiver start")
		// Shutdown stops the rule worker before the client drains.
		fc.AbortEvaluation(evalID)
		// An evaluation with nothing queued settles once the endpoint has begun to drain.
		draining := make(chan struct{})
		fc.BeginEvaluation(alert.EvalMeta{Namespace: "ns", Name: "idle", OnSettled: func(alert.EvalDeliverySummary) {
			close(draining)
		}})

		closeDone := make(chan error, 1)
		go func() {
			closeDone <- fc.Close()
		}()
		recvWithTimeout(t, draining, "drain start")
		fakeClock.Step(time.Second)
		close(answer)
		require.NoError(t, recvWithTimeout(t, closeDone, "drain Close completion"))

		require.Equal(t, int32(1), summaries.Load(), "the workers still run, so the summary is sent")
		require.Len(t, settled, 1)
		require.True(t, settled[0].Aborted)
		require.Equal(t, []alert.EndpointDeliveryOutcome{{EndpointID: epID, Attempted: true, Throttled: true}}, settled[0].Endpoints)
		require.Zero(t, fc.PendingEvaluations())
	})

	t.Run("exceeding 50s drain deadline cancels stuck worker and records shutdown drops for in-flight and queued items", func(t *testing.T) {
		fakeClock := clocktesting.NewFakeClock(time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC))
		inFlightStarted := make(chan struct{})

		sender := senderFunc(func(ctx context.Context, _ string, _ alert.Alert) error {
			select {
			case <-inFlightStarted:
			default:
				close(inFlightStarted)
			}
			<-ctx.Done()
			return ctx.Err()
		})

		fc, err := alert.NewFanoutClient(
			[]string{"http://hung-drain-50s.example:8080"},
			alert.WithSender(sender),
			alert.WithConcurrency(1),
			alert.WithClock(fakeClock),
			alert.WithDrainTimeout(20*time.Second),
			alert.WithMaxQueueItems(1),
		)
		require.NoError(t, err)
		epID := fc.EndpointIDs()[0]
		beforeShutdownDrops := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonShutdown))
		beforeOverflow := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonOverflow))

		require.NoError(t, fc.Open(context.Background()))
		var mu sync.Mutex
		var settled []alert.EvalDeliverySummary
		onSettled := func(s alert.EvalDeliverySummary) {
			mu.Lock()
			settled = append(settled, s)
			mu.Unlock()
		}
		// The in-flight row is the last one of a row-capped evaluation, and another evaluation's row
		// fills the queue, so a summary queued at the deadline would evict that row.
		capped := fc.BeginEvaluation(alert.EvalMeta{Namespace: "ns", Name: "hung", OnSettled: onSettled})
		require.NoError(t, fc.EnqueueEvaluation(context.Background(), capped, alert.Alert{Title: "hung-1", Severity: 2, Source: "ns/hung"}))
		recvWithTimeout(t, inFlightStarted, "hung receiver start")
		fc.SealEvaluation(capped, true, nil, 1, false)
		queued := fc.BeginEvaluation(alert.EvalMeta{Namespace: "ns", Name: "hung", OnSettled: onSettled})
		require.NoError(t, fc.EnqueueEvaluation(context.Background(), queued, alert.Alert{Title: "hung-queued-2", Severity: 2, Source: "ns/hung"}))
		fc.SealEvaluation(queued, false, nil, 0, false)

		closeDone := make(chan error, 1)
		go func() {
			closeDone <- fc.Close()
		}()

		require.Eventually(t, fc.Closed, 5*time.Second, time.Millisecond)
		fakeClock.Step(20 * time.Second)
		require.NoError(t, recvWithTimeout(t, closeDone, "drain Close completion"))

		require.Equal(t, beforeShutdownDrops+2, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonShutdown)))
		require.Equal(t, beforeOverflow, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonOverflow)))
		require.Equal(t, float64(0), metricValue(t, metrics.EndpointQueueDepth.WithLabelValues(epID)))
		// Deliveries cut off by shutdown settle as aborted, never as failures, and queue no summary.
		require.Len(t, settled, 2)
		for _, s := range settled {
			require.True(t, s.Aborted)
			require.Equal(t, []alert.EndpointDeliveryOutcome{{EndpointID: epID, Attempted: true}}, s.Endpoints)
		}
		require.Zero(t, fc.PendingEvaluations())
	})
}

func TestFanoutClient_ConcurrentBurst250AlertsWith429EndpointIsolation(t *testing.T) {
	const (
		numRules    = 10
		rowsPerRule = 25
		totalAlerts = numRules * rowsPerRule
	)

	type endpointRecorder struct {
		mu        sync.Mutex
		regular   []alert.Alert
		summaries []alert.Alert
	}
	newHealthyServer := func(rec *endpointRecorder) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var a alert.Alert
			if err := json.Unmarshal(body, &a); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			rec.mu.Lock()
			if strings.HasPrefix(a.Source, "notification-failure/") {
				rec.summaries = append(rec.summaries, a)
			} else {
				rec.regular = append(rec.regular, a)
			}
			rec.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		}))
	}

	var recA, recB, recThrottled endpointRecorder
	srvHealthyA := newHealthyServer(&recA)
	defer srvHealthyA.Close()
	srvHealthyB := newHealthyServer(&recB)
	defer srvHealthyB.Close()

	// Throttled endpoint allows the first alert per rule (201) and rejects subsequent regular alerts with HTTP 429,
	// while accepting notification-failure/<ns>/<name> summary alerts with 201 Created.
	var ruleHitsMu sync.Mutex
	ruleHits := make(map[string]int)
	srvThrottled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var a alert.Alert
		if err := json.Unmarshal(body, &a); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if strings.HasPrefix(a.Source, "notification-failure/") {
			recThrottled.mu.Lock()
			recThrottled.summaries = append(recThrottled.summaries, a)
			recThrottled.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			return
		}

		ruleHitsMu.Lock()
		ruleHits[a.Source]++
		hitNum := ruleHits[a.Source]
		ruleHitsMu.Unlock()

		if hitNum > 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		recThrottled.mu.Lock()
		recThrottled.regular = append(recThrottled.regular, a)
		recThrottled.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	defer srvThrottled.Close()

	fc, err := alert.NewFanoutClient(
		[]string{srvHealthyA.URL, srvHealthyB.URL, srvThrottled.URL},
		alert.WithConcurrency(10),
	)
	require.NoError(t, err)
	ids := fc.EndpointIDs()
	require.Len(t, ids, 3)

	beforeOverflowA := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(ids[0], alert.DropReasonOverflow))
	beforeOverflowB := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(ids[1], alert.DropReasonOverflow))
	beforeOverflowC := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(ids[2], alert.DropReasonOverflow))

	require.NoError(t, fc.Open(context.Background()))

	var producers sync.WaitGroup
	for rIdx := range numRules {
		producers.Add(1)
		go func(ruleNum int) {
			defer producers.Done()
			ns := "prod"
			name := fmt.Sprintf("burst-rule-%02d", ruleNum)
			evalID := fc.BeginEvaluation(alert.EvalMeta{
				Namespace:   ns,
				Name:        name,
				Destination: "icm://team",
				Region:      "eastus",
			})
			for row := range rowsPerRule {
				err := fc.EnqueueEvaluation(context.Background(), evalID, alert.Alert{
					Destination:   "icm://team",
					Title:         fmt.Sprintf("rule-%02d-row-%02d", ruleNum, row),
					Severity:      2,
					Source:        fmt.Sprintf("%s/%s", ns, name),
					CorrelationID: fmt.Sprintf("%s/%s://%d", ns, name, row),
				})
				require.NoError(t, err)
			}
			fc.SealEvaluation(evalID, false, nil, 0, false)
		}(rIdx)
	}
	producers.Wait()
	require.NoError(t, fc.Close())

	// Healthy endpoints receive ALL 250 alerts with 0 overflow drops and 0 notification-failure summaries
	require.Len(t, recA.regular, totalAlerts)
	require.Empty(t, recA.summaries)
	require.Len(t, recB.regular, totalAlerts)
	require.Empty(t, recB.summaries)

	require.Equal(t, beforeOverflowA, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(ids[0], alert.DropReasonOverflow)))
	require.Equal(t, beforeOverflowB, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(ids[1], alert.DropReasonOverflow)))
	require.Equal(t, beforeOverflowC, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(ids[2], alert.DropReasonOverflow)))

	// Throttled endpoint delivered 1 regular alert per rule (10 total) and emitted exact-1 summary per rule (10 total)
	require.Len(t, recThrottled.regular, numRules)
	require.Len(t, recThrottled.summaries, numRules)

	seenSummarySources := make(map[string]int, numRules)
	for _, s := range recThrottled.summaries {
		seenSummarySources[s.Source]++
		require.Equal(t, s.Source, s.CorrelationID)
		require.Equal(t, 3, s.Severity)
		require.Contains(t, s.Summary, "Alerts suppressed by throttling:")
		// 24 of the 25 rows were suppressed on srvThrottled (15 shown in table + "9 additional suppressed alerts are not shown")
		require.Contains(t, s.Summary, "9 additional suppressed alerts are not shown")
	}
	require.Len(t, seenSummarySources, numRules)
	for src, count := range seenSummarySources {
		require.Equal(t, 1, count, "expected exact-1 summary POST for %s", src)
	}
}

func TestClientAndFanout_Truncated400BodyStillFailsPermanentlyWithoutRetry(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		hj, ok := w.(http.Hijacker)
		require.True(t, ok)
		conn, buf, err := hj.Hijack()
		require.NoError(t, err)
		// Declare Content-Length: 500 on a 400 response, send 7 bytes, and close socket -> io.ErrUnexpectedEOF
		_, _ = buf.WriteString("HTTP/1.1 400 SECRET_REASON\r\nContent-Length: 500\r\nConnection: close\r\n\r\npartial")
		_ = buf.Flush()
		_ = conn.Close()
	}))
	defer srv.Close()

	cli, err := alert.NewClient(time.Second)
	require.NoError(t, err)
	var statusErr *alert.StatusError
	require.ErrorAs(t, cli.Create(context.Background(), srv.URL+"/alerts", alert.Alert{Title: "truncated-400"}), &statusErr)
	require.Equal(t, http.StatusBadRequest, statusErr.StatusCode)
	require.EqualError(t, statusErr, "write failed: HTTP 400")
	require.False(t, statusErr.Retryable())
	hits.Store(0)

	fc, err := alert.NewFanoutClient(
		[]string{srv.URL},
		alert.WithConcurrency(1),
		alert.WithBackoff(5*time.Millisecond, 10*time.Millisecond, 3),
	)
	require.NoError(t, err)
	epID := fc.EndpointIDs()[0]
	beforePerm := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonPermanentError))

	require.NoError(t, fc.Open(context.Background()))
	require.NoError(t, fc.Create(context.Background(), "", alert.Alert{
		Title:    "truncated-400",
		Severity: 2,
		Source:   "ns/trunc-400",
	}))
	require.NoError(t, fc.Close())

	require.Equal(t, int32(1), hits.Load(), "truncated 400 response must not be retried")
	require.Equal(t, beforePerm+1, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonPermanentError)))
}

func TestClientAndFanout_Truncated502BodyIsRetried(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		hj, ok := w.(http.Hijacker)
		require.True(t, ok)
		conn, buf, err := hj.Hijack()
		require.NoError(t, err)
		// Declare Content-Length: 500 on a 502 response, send 7 bytes, and close socket -> io.ErrUnexpectedEOF
		_, _ = buf.WriteString("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 500\r\nConnection: close\r\n\r\npartial")
		_ = buf.Flush()
		_ = conn.Close()
	}))
	defer srv.Close()

	cli, err := alert.NewClient(time.Second)
	require.NoError(t, err)
	var statusErr *alert.StatusError
	require.ErrorAs(t, cli.Create(context.Background(), srv.URL+"/alerts", alert.Alert{Title: "truncated-502"}), &statusErr)
	require.Equal(t, http.StatusBadGateway, statusErr.StatusCode)
	require.EqualError(t, statusErr, "write failed: HTTP 502")
	require.True(t, statusErr.Retryable())
	hits.Store(0)

	fc, err := alert.NewFanoutClient(
		[]string{srv.URL},
		alert.WithConcurrency(1),
		alert.WithBackoff(5*time.Millisecond, 10*time.Millisecond, 3),
	)
	require.NoError(t, err)
	epID := fc.EndpointIDs()[0]
	beforeExhausted := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonRetriesExhausted))

	require.NoError(t, fc.Open(context.Background()))
	require.NoError(t, fc.Create(context.Background(), "", alert.Alert{
		Title:    "truncated-502",
		Severity: 2,
		Source:   "ns/trunc-502",
	}))
	require.NoError(t, fc.Close())

	require.Equal(t, int32(4), hits.Load(), "truncated 502 response must be retried up to the retry limit")
	require.Equal(t, beforeExhausted+1, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonRetriesExhausted)))
}

func TestFanoutClient_RequestBuildErrorIsNotRetried(t *testing.T) {
	cli, err := alert.NewClient(time.Second)
	require.NoError(t, err)
	var attempts atomic.Int32
	var buildErr error
	fc, err := alert.NewFanoutClient(
		[]string{"http://receiver.example"},
		alert.WithConcurrency(1),
		alert.WithBackoff(5*time.Millisecond, 10*time.Millisecond, 3),
		// Endpoints are validated before delivery, so hand the real client a URL it cannot build a request for.
		alert.WithSender(senderFunc(func(ctx context.Context, _ string, a alert.Alert) error {
			attempts.Add(1)
			buildErr = cli.Create(ctx, "http://receiver.example:SECRET_PORT/SECRET_PATH?sig=SECRET_TOKEN", a)
			return buildErr
		})),
	)
	require.NoError(t, err)
	epID := fc.EndpointIDs()[0]
	beforePerm := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonPermanentError))

	require.NoError(t, fc.Open(context.Background()))
	require.NoError(t, fc.Create(context.Background(), "", alert.Alert{
		Title:    "unbuildable-request",
		Severity: 2,
		Source:   "ns/unbuildable",
	}))
	require.NoError(t, fc.Close())

	require.Equal(t, int32(1), attempts.Load(), "a request that cannot be built must not be retried")
	require.EqualError(t, buildErr, "invalid notification endpoint URL")
	var parseErr *url.Error
	require.ErrorAs(t, buildErr, &parseErr)
	var rc interface{ Retryable() bool }
	require.ErrorAs(t, buildErr, &rc)
	require.False(t, rc.Retryable())
	require.Equal(t, beforePerm+1, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonPermanentError)),
		"the fanout records a permanent failure, not a delivery")
}

func TestClientAndFanout_RefusedConnectionIsRetried(t *testing.T) {
	const refused = "http://127.0.0.1:1" // nothing listens on port 1
	cli, err := alert.NewClient(time.Second)
	require.NoError(t, err)
	err = cli.Create(context.Background(), refused+"/SECRET_PATH?sig=SECRET_TOKEN", alert.Alert{Title: "refused-connection"})
	require.EqualError(t, err, "notification request failed")
	var transportErr *url.Error
	require.ErrorAs(t, err, &transportErr)

	fc, err := alert.NewFanoutClient(
		[]string{refused},
		alert.WithConcurrency(1),
		alert.WithBackoff(5*time.Millisecond, 10*time.Millisecond, 3),
	)
	require.NoError(t, err)
	epID := fc.EndpointIDs()[0]
	beforeExhausted := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonRetriesExhausted))

	require.NoError(t, fc.Open(context.Background()))
	require.NoError(t, fc.Create(context.Background(), "", alert.Alert{
		Title:    "refused-connection",
		Severity: 2,
		Source:   "ns/refused",
	}))
	require.NoError(t, fc.Close())

	require.Equal(t, beforeExhausted+1, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonRetriesExhausted)),
		"a refused connection must be retried up to the retry limit")
}

func TestFanoutClient_Stalled400BodyTimeoutStillFailsPermanentlyWithoutRetry(t *testing.T) {
	var hits atomic.Int32
	stopHandler := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Length", "1024")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("head"))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		// Stall the body past the per-attempt timeout
		select {
		case <-r.Context().Done():
		case <-stopHandler:
		}
	}))
	defer srv.Close()
	defer close(stopHandler)

	fc, err := alert.NewFanoutClient(
		[]string{srv.URL},
		alert.WithConcurrency(1),
		alert.WithTimeout(time.Second),
		alert.WithBackoff(5*time.Millisecond, 10*time.Millisecond, 3),
	)
	require.NoError(t, err)
	epID := fc.EndpointIDs()[0]
	beforePerm := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonPermanentError))

	require.NoError(t, fc.Open(context.Background()))
	require.NoError(t, fc.Create(context.Background(), "", alert.Alert{
		Title:    "stalled-400",
		Severity: 2,
		Source:   "ns/stalled-400",
	}))

	require.NoError(t, fc.Close())
	require.Equal(t, int32(1), hits.Load(), "400 response whose body stalls until per-attempt timeout must not be retried")
	require.Equal(t, beforePerm+1, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonPermanentError)))
}

func TestFanoutClient_SameHostPerEndpointTransportIsolationUnder100Concurrency(t *testing.T) {
	const workers = 100
	var slowInFlight atomic.Int32
	allSlowOccupied := make(chan struct{})
	releaseSlow := make(chan struct{})
	releaseSlowOnce := sync.OnceFunc(func() { close(releaseSlow) })
	var fastDelivered atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/slow/") {
			if slowInFlight.Add(1) == workers {
				close(allSlowOccupied)
			}
			<-releaseSlow
			w.WriteHeader(http.StatusCreated)
			return
		}
		fastDelivered.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	defer releaseSlowOnce()

	fc, err := alert.NewFanoutClient(
		[]string{srv.URL + "/slow", srv.URL + "/fast"},
		alert.WithConcurrency(workers),
	)
	require.NoError(t, err)
	require.NoError(t, fc.Open(context.Background()))
	defer func() {
		releaseSlowOnce()
		_ = fc.Close()
	}()

	for i := range workers {
		require.NoError(t, fc.Create(context.Background(), "", alert.Alert{
			Title:    fmt.Sprintf("msg-%d", i),
			Severity: 2,
			Source:   "ns/same-host",
		}))
	}

	recvWithTimeout(t, allSlowOccupied, "100 slow workers occupied")

	// While all 100 connections on /slow are occupied against srv.URL's host, send one more alert:
	// /fast on the SAME host has its own isolated *http.Transport and delivers immediately.
	require.NoError(t, fc.Create(context.Background(), "", alert.Alert{
		Title:    "fast-probe",
		Severity: 2,
		Source:   "ns/same-host",
	}))
	require.Eventually(t, func() bool {
		return fastDelivered.Load() == workers+1
	}, 2*time.Second, 5*time.Millisecond)

	releaseSlowOnce()
	require.NoError(t, fc.Close())
}

func TestFanoutClient_OversizedAlertRejectedWithoutEvictingQueuedItems(t *testing.T) {
	inFlightStarted := make(chan struct{})
	releaseInFlight := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(releaseInFlight) })
	defer releaseOnce()

	var mu sync.Mutex
	var delivered []string

	sender := senderFunc(func(_ context.Context, _ string, a alert.Alert) error {
		if a.Title == "inflight-1" {
			close(inFlightStarted)
			<-releaseInFlight
		}
		mu.Lock()
		delivered = append(delivered, a.Title)
		mu.Unlock()
		return nil
	})

	fc, err := alert.NewFanoutClient(
		[]string{"http://oversized-check.example:8080"},
		alert.WithSender(sender),
		alert.WithConcurrency(1),
	)
	require.NoError(t, err)
	epID := fc.EndpointIDs()[0]
	beforeOversized := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonOversized))
	beforeOverflow := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonOverflow))

	require.NoError(t, fc.Open(context.Background()))
	defer func() {
		releaseOnce()
		_ = fc.Close()
	}()

	require.NoError(t, fc.Create(context.Background(), "", alert.Alert{
		Title:    "inflight-1",
		Severity: 2,
		Source:   "ns/oversized-rule",
	}))
	recvWithTimeout(t, inFlightStarted, "inflight-1 started")

	// Queue 3 normal notifications behind inflight-1.
	for _, title := range []string{"queued-1", "queued-2", "queued-3"} {
		require.NoError(t, fc.Create(context.Background(), "", alert.Alert{
			Title:    title,
			Severity: 2,
			Source:   "ns/oversized-rule",
		}))
	}
	require.Equal(t, float64(3), metricValue(t, metrics.EndpointQueueDepth.WithLabelValues(epID)))

	// Enqueue an oversized (> 200 KiB) alert inside a tracked evaluation that also emits a throttled summary.
	evalID := fc.BeginEvaluation(alert.EvalMeta{
		Namespace:   "ns",
		Name:        "oversized-rule",
		Destination: "dest",
		Region:      "eastus",
	})
	oversizedPayload := strings.Repeat("X", alert.DefaultMaxAlertBytes)
	require.NoError(t, fc.EnqueueEvaluation(context.Background(), evalID, alert.Alert{
		Title:       "oversized-row",
		Description: oversizedPayload,
		Severity:    2,
		Source:      "ns/oversized-rule",
	}))
	fc.SealEvaluation(evalID, true, []alert.SuppressedAlert{{Title: "suppressed-1", Severity: 2}}, 1, false)

	// Oversized row is rejected immediately without evicting any of queued-1..3, and its eval ref is decremented
	// so SealEvaluation immediately enqueues the summary item behind queued-1..3 (depth = 4).
	require.Equal(t, beforeOversized+1, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonOversized)))
	require.Equal(t, beforeOverflow, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonOverflow)))
	require.Equal(t, float64(4), metricValue(t, metrics.EndpointQueueDepth.WithLabelValues(epID)))

	releaseOnce()
	require.NoError(t, fc.Close())

	require.Equal(t, []string{
		"inflight-1",
		"queued-1",
		"queued-2",
		"queued-3",
		"Alert ns/oversized-rule has too many notifications in eastus",
	}, delivered)
}

func TestFanoutClient_SendOnceCappedAtItemDeadline(t *testing.T) {
	t.Run("dequeued at age 4m59s cancels attempt at 5m00s deadline rather than 5m59s", func(t *testing.T) {
		fakeClock := clocktesting.NewFakeClock(time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC))
		blockerStarted := make(chan struct{})
		releaseBlocker := make(chan struct{})
		releaseBlockerOnce := sync.OnceFunc(func() { close(releaseBlocker) })
		defer releaseBlockerOnce()

		targetStarted := make(chan struct{})
		targetCancelled := make(chan struct{})

		sender := senderFunc(func(ctx context.Context, _ string, a alert.Alert) error {
			if a.Title == "blocker" {
				close(blockerStarted)
				<-releaseBlocker
				return nil
			}
			close(targetStarted)
			<-ctx.Done()
			close(targetCancelled)
			return ctx.Err()
		})

		fc, err := alert.NewFanoutClient(
			[]string{"http://deadline-cap.example:8080"},
			alert.WithSender(sender),
			alert.WithConcurrency(1),
			alert.WithClock(fakeClock),
		)
		require.NoError(t, err)
		epID := fc.EndpointIDs()[0]
		beforeTTL := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonTTLExpired))
		beforeSuccess := metricValue(t, metrics.NotificationsSentTotal.WithLabelValues(epID, alert.OutcomeSuccess))

		require.NoError(t, fc.Open(context.Background()))
		defer func() {
			releaseBlockerOnce()
			_ = fc.Close()
		}()

		require.NoError(t, fc.Create(context.Background(), "", alert.Alert{Title: "blocker", Severity: 1, Source: "ns/cap"}))
		recvWithTimeout(t, blockerStarted, "blocker started")

		// Enqueue target at t = 0 (deadline = t + 5m).
		require.NoError(t, fc.Create(context.Background(), "", alert.Alert{Title: "aged-alert", Severity: 2, Source: "ns/cap"}))

		// Advance clock to 4m59s while blocker occupies the worker, then release blocker so target dequeues with 1s TTL left.
		fakeClock.Step(4*time.Minute + 59*time.Second)
		releaseBlockerOnce()
		recvWithTimeout(t, targetStarted, "target started at 4m59s")
		require.Eventually(t, fakeClock.HasWaiters, 5*time.Second, time.Millisecond)

		// At 4m59.9s, target attempt is still active.
		fakeClock.Step(900 * time.Millisecond)
		select {
		case <-targetCancelled:
			t.Fatal("target cancelled before 5m item.deadline")
		default:
		}

		// At 5m00s, target attempt is cancelled immediately at item.deadline and dropped as ttl_expired.
		fakeClock.Step(100 * time.Millisecond)
		recvWithTimeout(t, targetCancelled, "target cancelled at 5m00s item.deadline")
		require.Eventually(t, func() bool {
			return metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonTTLExpired)) == beforeTTL+1
		}, 5*time.Second, time.Millisecond)

		require.NoError(t, fc.Close())
		require.Equal(t, beforeSuccess+1, metricValue(t, metrics.NotificationsSentTotal.WithLabelValues(epID, alert.OutcomeSuccess)), "only blocker succeeded")
	})

	t.Run("late nil response after item.deadline is classified as ttl_expired and not counted as success", func(t *testing.T) {
		fakeClock := clocktesting.NewFakeClock(time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC))
		started := make(chan struct{})
		finishLate := make(chan struct{})

		sender := senderFunc(func(ctx context.Context, _ string, _ alert.Alert) error {
			close(started)
			<-ctx.Done()
			<-finishLate
			return nil
		})

		fc, err := alert.NewFanoutClient(
			[]string{"http://late-delivery.example:8080"},
			alert.WithSender(sender),
			alert.WithConcurrency(1),
			alert.WithClock(fakeClock),
			alert.WithMaxItemAge(5*time.Second),
		)
		require.NoError(t, err)
		epID := fc.EndpointIDs()[0]
		beforeTTL := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonTTLExpired))
		beforeSuccess := metricValue(t, metrics.NotificationsSentTotal.WithLabelValues(epID, alert.OutcomeSuccess))

		require.NoError(t, fc.Open(context.Background()))
		require.NoError(t, fc.Create(context.Background(), "", alert.Alert{Title: "late-ok", Severity: 2, Source: "ns/late-rule"}))

		recvWithTimeout(t, started, "late attempt started")
		require.Eventually(t, fakeClock.HasWaiters, 5*time.Second, time.Millisecond)

		// Advance clock to the 5s item.deadline so attemptCtx cancels, then let sender return nil past deadline.
		fakeClock.Step(5 * time.Second)
		close(finishLate)

		require.NoError(t, fc.Close())
		require.Equal(t, beforeTTL+1, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonTTLExpired)))
		require.Equal(t, beforeSuccess, metricValue(t, metrics.NotificationsSentTotal.WithLabelValues(epID, alert.OutcomeSuccess)))
	})

	t.Run("429 headers trigger throttling without waiting for a stalled response body", func(t *testing.T) {
		releaseBody := make(chan struct{})
		releaseBodyOnce := sync.OnceFunc(func() { close(releaseBody) })

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Length", "2048")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("throttled"))
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-releaseBody:
			}
		}))
		defer srv.Close()
		defer releaseBodyOnce()

		fc, err := alert.NewFanoutClient(
			[]string{srv.URL},
			alert.WithConcurrency(1),
			alert.WithTimeout(30*time.Second),
		)
		require.NoError(t, err)
		epID := fc.EndpointIDs()[0]
		beforeTTL := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonTTLExpired))
		beforeThrottledDrop := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonThrottled))
		beforeThrottledSent := metricValue(t, metrics.NotificationsSentTotal.WithLabelValues(epID, alert.OutcomeThrottled))

		require.NoError(t, fc.Open(context.Background()))
		defer func() {
			releaseBodyOnce()
			_ = fc.Close()
		}()

		require.NoError(t, fc.Create(context.Background(), "", alert.Alert{
			Title:    "stalled-429-body",
			Severity: 2,
			Source:   "ns/stalled-429-ttl",
		}))

		require.Eventually(t, func() bool {
			return metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonThrottled)) == beforeThrottledDrop+1
		}, 3*time.Second, 5*time.Millisecond)

		releaseBodyOnce()
		require.NoError(t, fc.Close())

		require.Equal(t, beforeTTL, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonTTLExpired)))
		require.Equal(t, beforeThrottledDrop+1, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonThrottled)))
		require.Equal(t, beforeThrottledSent+1, metricValue(t, metrics.NotificationsSentTotal.WithLabelValues(epID, alert.OutcomeThrottled)))
	})

	t.Run("201 headers count as success without waiting for a stalled response body", func(t *testing.T) {
		releaseBody := make(chan struct{})
		releaseBodyOnce := sync.OnceFunc(func() { close(releaseBody) })

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Length", "2048")
			w.WriteHeader(http.StatusCreated)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-releaseBody:
			}
		}))
		defer srv.Close()
		defer releaseBodyOnce()

		fc, err := alert.NewFanoutClient(
			[]string{srv.URL},
			alert.WithConcurrency(1),
			alert.WithTimeout(30*time.Second),
			alert.WithMaxItemAge(250*time.Millisecond),
		)
		require.NoError(t, err)
		epID := fc.EndpointIDs()[0]
		beforeTTL := metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonTTLExpired))
		beforeSuccess := metricValue(t, metrics.NotificationsSentTotal.WithLabelValues(epID, alert.OutcomeSuccess))

		require.NoError(t, fc.Open(context.Background()))
		defer func() {
			releaseBodyOnce()
			_ = fc.Close()
		}()

		require.NoError(t, fc.Create(context.Background(), "", alert.Alert{
			Title:    "stalled-201-body",
			Severity: 2,
			Source:   "ns/stalled-201-ttl",
		}))

		require.Eventually(t, func() bool {
			return metricValue(t, metrics.NotificationsSentTotal.WithLabelValues(epID, alert.OutcomeSuccess)) == beforeSuccess+1
		}, 3*time.Second, 5*time.Millisecond)

		releaseBodyOnce()
		require.NoError(t, fc.Close())

		require.Equal(t, beforeTTL, metricValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(epID, alert.DropReasonTTLExpired)))
		require.Equal(t, beforeSuccess+1, metricValue(t, metrics.NotificationsSentTotal.WithLabelValues(epID, alert.OutcomeSuccess)))
	})
}
