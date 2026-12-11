package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Azure/adx-mon/alerter/alert"
	"github.com/Azure/adx-mon/alerter/rules"
	alertrulev1 "github.com/Azure/adx-mon/api/v1"
	"github.com/Azure/adx-mon/metrics"
	azquery "github.com/Azure/azure-kusto-go/azkustodata/query"
	aztypes "github.com/Azure/azure-kusto-go/azkustodata/types"
	azvalue "github.com/Azure/azure-kusto-go/azkustodata/value"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type sliceRuleStore struct {
	rules []*rules.Rule
}

func (s *sliceRuleStore) Rules() []*rules.Rule {
	return s.rules
}

func TestExecutor_FanoutConcurrentBurst10Rules25RowsAnd429Isolation(t *testing.T) {
	const (
		numRules    = 10
		rowsPerRule = 25
		totalAlerts = numRules * rowsPerRule
	)

	type recorded struct {
		mu        sync.Mutex
		regular   []alert.Alert
		summaries []alert.Alert
	}
	makeHealthy := func(rec *recorded) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var a alert.Alert
			if err := json.Unmarshal(b, &a); err != nil {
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

	var rec1, rec2, rec429 recorded
	healthy1 := makeHealthy(&rec1)
	defer healthy1.Close()
	healthy2 := makeHealthy(&rec2)
	defer healthy2.Close()

	srv429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var a alert.Alert
		if err := json.Unmarshal(b, &a); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if strings.HasPrefix(a.Source, "notification-failure/") {
			rec429.mu.Lock()
			rec429.summaries = append(rec429.summaries, a)
			rec429.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv429.Close()

	fc, err := alert.NewFanoutClient(
		[]string{healthy1.URL, healthy2.URL, srv429.URL},
		alert.WithConcurrency(10),
	)
	require.NoError(t, err)
	ids := fc.EndpointIDs()
	beforeOverflow := make([]float64, len(ids))
	for i, id := range ids {
		beforeOverflow[i] = getCounterValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(id, alert.DropReasonOverflow))
	}

	var queriesCompleted atomic.Int32
	kcli := &fakeKustoClient{
		queryFn: func(ctx context.Context, qc *QueryContext, handler func(context.Context, string, *QueryContext, azquery.Row) error) (error, int) {
			cols := azquery.Columns{
				testColumn(0, "Title", aztypes.String),
				testColumn(1, "Severity", aztypes.Long),
				testColumn(2, "Summary", aztypes.String),
				testColumn(3, "CorrelationId", aztypes.String),
			}
			for i := range rowsPerRule {
				row := testRow(cols, azvalue.Values{
					azvalue.NewString(fmt.Sprintf("%s-row-%02d", qc.Rule.Name, i)),
					azvalue.NewLong(2),
					azvalue.NewString("row summary"),
					azvalue.NewString(fmt.Sprintf("corr-%02d", i)),
				})
				if err := handler(ctx, "https://fakedb.mockcluster.kusto.windows.net", qc, row); err != nil {
					return err, i + 1
				}
			}
			queriesCompleted.Add(1)
			return nil, rowsPerRule
		},
	}

	ruleList := make([]*rules.Rule, numRules)
	for i := range numRules {
		ruleList[i] = &rules.Rule{
			Namespace:   "burst-ns",
			Name:        fmt.Sprintf("rule-%02d", i),
			Database:    "fakedb",
			Destination: "icm://owning-team",
			Interval:    time.Hour,
			Query:       "Metrics | take 25",
		}
	}

	require.NoError(t, fc.Open(context.Background()))
	exec := NewExecutor(ExecutorOpts{
		AlertCli:    fc,
		KustoClient: kcli,
		RuleStore:   &sliceRuleStore{rules: ruleList},
		Region:      "westus2",
		Concurrency: 10,
	})
	execCtx, execCancel := context.WithCancel(context.Background())
	require.NoError(t, exec.Open(execCtx))

	require.Eventually(t, func() bool {
		return queriesCompleted.Load() == numRules
	}, 5*time.Second, 5*time.Millisecond)

	// Graceful shutdown sequence: cancel service ctx, close Executor producers first, then drain FanoutClient.
	execCancel()
	require.NoError(t, exec.Close())
	require.NoError(t, fc.Close())

	require.Len(t, rec1.regular, totalAlerts)
	require.Empty(t, rec1.summaries)
	require.Len(t, rec2.regular, totalAlerts)
	require.Empty(t, rec2.summaries)
	for i, id := range ids {
		require.Equal(t, beforeOverflow[i], getCounterValue(t, metrics.NotificationsDroppedTotal.WithLabelValues(id, alert.DropReasonOverflow)))
	}

	require.Empty(t, rec429.regular)
	require.Len(t, rec429.summaries, numRules)

	bySource := make(map[string]alert.Alert, numRules)
	for _, s := range rec429.summaries {
		_, dup := bySource[s.Source]
		require.False(t, dup, "duplicate summary POST for %s", s.Source)
		bySource[s.Source] = s
		require.Contains(t, s.Summary, "Click here to show query")
		require.Contains(t, s.Summary, "10 additional suppressed alerts are not shown")
	}
}

func TestExecutor_FanoutCombinedKustoOverflowAndHTTP429StillEmitsExactOneSummary(t *testing.T) {
	var healthyRegular, healthySummaries, throttledSummaries atomic.Int32
	blockerStarted := make(chan struct{})
	releaseBlocker := make(chan struct{})

	srvHealthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var a alert.Alert
		_ = json.Unmarshal(b, &a)
		if a.Title == "blocker" {
			close(blockerStarted)
			<-releaseBlocker
			w.WriteHeader(http.StatusCreated)
			return
		}
		if strings.HasPrefix(a.Source, "notification-failure/") {
			healthySummaries.Add(1)
		} else {
			healthyRegular.Add(1)
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srvHealthy.Close()

	srv429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var a alert.Alert
		_ = json.Unmarshal(b, &a)
		if a.Title == "blocker" {
			w.WriteHeader(http.StatusCreated)
			return
		}
		if strings.HasPrefix(a.Source, "notification-failure/") {
			throttledSummaries.Add(1)
			w.WriteHeader(http.StatusCreated)
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv429.Close()

	// Single worker occupied on "blocker" while the 26-row evaluation queues its 25 allowed rows and seals overflow:
	// healthy endpoint must still deliver all 25 allowed rows before emitting its exact-1 overflow summary.
	fc, err := alert.NewFanoutClient([]string{srvHealthy.URL, srv429.URL}, alert.WithConcurrency(1))
	require.NoError(t, err)
	require.NoError(t, fc.Open(context.Background()))

	require.NoError(t, fc.Create(context.Background(), "", alert.Alert{Title: "blocker", Severity: 1, Source: "other/rule"}))
	select {
	case <-blockerStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out after 5s waiting for blockerStarted")
	}

	kcli := &fakeKustoClient{
		queryFn: func(ctx context.Context, qc *QueryContext, handler func(context.Context, string, *QueryContext, azquery.Row) error) (error, int) {
			cols := azquery.Columns{
				testColumn(0, "Title", aztypes.String),
				testColumn(1, "Severity", aztypes.Long),
			}
			for i := range 25 {
				row := testRow(cols, azvalue.Values{
					azvalue.NewString(fmt.Sprintf("row-%d", i)),
					azvalue.NewLong(2),
				})
				if err := handler(ctx, "https://fakedb.mockcluster.kusto.windows.net", qc, row); err != nil {
					return err, i + 1
				}
			}
			var overflow ThrottledNotificationsError
			overflow.Add(AlertResult{Title: "kusto-overflow-row-26", Severity: 2})
			return fmt.Errorf("row cap exceeded: %w", &overflow), 26
		},
	}

	rule := &rules.Rule{
		Namespace:   "combo-ns",
		Name:        "combo-rule",
		Database:    "fakedb",
		Destination: "icm://owning-team",
		Query:       "Metrics | take 100",
	}

	exec := NewExecutor(ExecutorOpts{
		AlertCli:    fc,
		KustoClient: kcli,
		RuleStore:   &sliceRuleStore{rules: []*rules.Rule{rule}},
		Region:      "westus2",
		Concurrency: 4,
	})
	exec.RunOnce(context.Background())

	// Evaluation has already sealed with row-cap overflow while all 25 allowed rows are still queued on srvHealthy!
	close(releaseBlocker)
	require.NoError(t, fc.Close())

	require.Equal(t, int32(25), healthyRegular.Load(), "healthy endpoint must deliver all 25 allowed rows before row-cap summary")
	require.Equal(t, int32(1), healthySummaries.Load())
	require.Equal(t, int32(1), throttledSummaries.Load())
}

const (
	healthyHookURL = "http://delivery-healthy.example:8080"
	testedHookURL  = "http://delivery-tested.example:8080"
)

var errBadRequest = &alert.StatusError{StatusCode: http.StatusBadRequest, Status: "400 Bad Request"}

// deliverySender answers the tested webhook with respond and accepts everything on the others.
type deliverySender func(a alert.Alert) error

func (f deliverySender) Create(_ context.Context, endpoint string, a alert.Alert) error {
	if !strings.HasPrefix(endpoint, testedHookURL) {
		return nil
	}
	return f(a)
}

// settlementCounter is an open FanoutClient that counts how often evaluations settle.
type settlementCounter struct {
	*alert.FanoutClient
	settled atomic.Int32
}

func newSettlementCounter(t *testing.T, respond deliverySender) *settlementCounter {
	t.Helper()
	fc, err := alert.NewFanoutClient([]string{healthyHookURL, testedHookURL}, alert.WithSender(respond), alert.WithConcurrency(1))
	require.NoError(t, err)
	require.NoError(t, fc.Open(context.Background()))
	return &settlementCounter{FanoutClient: fc}
}

func (c *settlementCounter) BeginEvaluation(meta alert.EvalMeta) uint64 {
	onSettled := meta.OnSettled
	meta.OnSettled = func(s alert.EvalDeliverySummary) {
		c.settled.Add(1)
		if onSettled != nil {
			onSettled(s)
		}
	}
	return c.FanoutClient.BeginEvaluation(meta)
}

// newDeliveryRule stores an AlertRule in a fake API server and returns the rule the alerter loaded from it.
func newDeliveryRule(t *testing.T, name string, funcs interceptor.Funcs, conditions ...metav1.Condition) (client.Client, *rules.Rule) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, alertrulev1.AddToScheme(scheme))
	obj := &alertrulev1.AlertRule{
		Namespace: "delivery-ns", Name: name, UID: types.UID(name + "-uid"), Generation: 3,
		Spec:   alertrulev1.AlertRuleSpec{Database: "fakedb", Interval: metav1.Duration{Duration: time.Hour}, Query: "Metrics", Destination: "icm://owning-team"},
		Status: alertrulev1.AlertRuleStatus{Conditions: conditions},
	}
	ctrlCli := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&alertrulev1.AlertRule{}).
		WithObjects(obj).WithInterceptorFuncs(funcs).Build()
	return ctrlCli, &rules.Rule{
		Namespace: obj.Namespace, Name: obj.Name, UID: string(obj.UID), Generation: obj.Generation,
		Database: "fakedb", Interval: time.Hour, Query: "Metrics", Destination: "icm://owning-team",
	}
}

func getDeliveryRule(t require.TestingT, ctrlCli client.Client, rule *rules.Rule) *alertrulev1.AlertRule {
	obj := &alertrulev1.AlertRule{}
	require.NoError(t, ctrlCli.Get(context.Background(), types.NamespacedName{Namespace: rule.Namespace, Name: rule.Name}, obj))
	return obj
}

func deliveryConditionOf(t require.TestingT, ctrlCli client.Client, rule *rules.Rule) *metav1.Condition {
	return meta.FindStatusCondition(getDeliveryRule(t, ctrlCli, rule).Status.Conditions, alertrulev1.ConditionNotificationDelivery)
}

// kustoRows is a Kusto client whose query returns one row per title and then err.
func kustoRows(err error, titles ...string) *fakeKustoClient {
	return &fakeKustoClient{queryFn: func(ctx context.Context, qc *QueryContext, handler func(context.Context, string, *QueryContext, azquery.Row) error) (error, int) {
		cols := azquery.Columns{testColumn(0, "Title", aztypes.String), testColumn(1, "Severity", aztypes.Long)}
		for i, title := range titles {
			if herr := handler(ctx, "https://fakedb.mockcluster.kusto.windows.net", qc, testRow(cols, azvalue.Values{azvalue.NewString(title), azvalue.NewLong(2)})); herr != nil {
				return herr, i + 1
			}
		}
		return err, len(titles)
	}}
}

// runFirstEvaluation runs the rule's first evaluation and shuts down in the service's order: the
// executor, then the notification drain, then the delivery status writer.
func runFirstEvaluation(t *testing.T, cli *settlementCounter, kusto Client, ctrlCli client.Client, rule *rules.Rule, wantQueryStatus string) {
	t.Helper()
	exec := NewExecutor(ExecutorOpts{
		AlertCli:    cli,
		KustoClient: kusto,
		RuleStore:   &sliceRuleStore{rules: []*rules.Rule{rule}},
		Region:      "westus2",
		Concurrency: 1,
		CtrlCli:     ctrlCli,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, exec.Open(ctx))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		require.Equal(c, wantQueryStatus, getDeliveryRule(c, ctrlCli, rule).Status.Status)
	}, 5*time.Second, time.Millisecond)
	cancel()
	require.NoError(t, exec.Close())
	require.NoError(t, cli.Close())
	exec.CloseDeliveryStatus()
}

func TestExecutor_FanoutRowCapSummaryDecidesDeliveryCondition(t *testing.T) {
	// A Kusto row cap delivers the 25 allowed rows and then one notification-failure summary to every
	// endpoint. The row cap alone never marks an endpoint throttled; the summary's own answer counts.
	var overflow ThrottledNotificationsError
	overflow.Add(AlertResult{Title: "row-26", Severity: 2})
	titles := make([]string, 25)
	for i := range titles {
		titles[i] = fmt.Sprintf("row-%02d", i)
	}

	for _, tc := range []struct {
		summaryErr error
		wantStatus metav1.ConditionStatus
		wantReason string
	}{
		{nil, metav1.ConditionTrue, alertrulev1.ReasonDeliveryHealthy},
		{alert.ErrTooManyRequests, metav1.ConditionFalse, alertrulev1.ReasonDeliveryThrottled},
		{errBadRequest, metav1.ConditionFalse, alertrulev1.ReasonDeliveryFailed},
	} {
		t.Run(tc.wantReason, func(t *testing.T) {
			var rows, summaries atomic.Int32
			cli := newSettlementCounter(t, func(a alert.Alert) error {
				if strings.HasPrefix(a.Source, "notification-failure/") {
					summaries.Add(1)
					return tc.summaryErr
				}
				rows.Add(1)
				return nil
			})
			ctrlCli, rule := newDeliveryRule(t, "row-cap", interceptor.Funcs{})

			runFirstEvaluation(t, cli, kustoRows(fmt.Errorf("row cap exceeded: %w", &overflow), titles...), ctrlCli, rule, "Throttled")

			require.Equal(t, int32(25), rows.Load())
			require.Equal(t, int32(1), summaries.Load(), "exactly one summary")
			require.Equal(t, int32(1), cli.settled.Load(), "exactly one settlement")
			require.Zero(t, cli.PendingEvaluations())
			cond := deliveryConditionOf(t, ctrlCli, rule)
			require.NotNil(t, cond)
			require.Equal(t, tc.wantStatus, cond.Status)
			require.Equal(t, tc.wantReason, cond.Reason)
			require.Equal(t, rule.Generation, cond.ObservedGeneration)
			if tc.summaryErr != nil {
				require.Contains(t, cond.Message, cli.EndpointIDs()[1])
				require.NotContains(t, cond.Message, cli.EndpointIDs()[0])
			}
		})
	}
}

func TestExecutor_FanoutOnlyReceiverThrottlesAnUncappedRow(t *testing.T) {
	// One row under the row cap and one receiver, which answers HTTP 429: the query succeeded, so
	// status.status stays Success, and the delivery condition reports the throttle.
	fc, err := alert.NewFanoutClient([]string{testedHookURL}, alert.WithConcurrency(1),
		alert.WithSender(deliverySender(func(alert.Alert) error { return alert.ErrTooManyRequests })))
	require.NoError(t, err)
	require.NoError(t, fc.Open(context.Background()))
	cli := &settlementCounter{FanoutClient: fc}
	ctrlCli, rule := newDeliveryRule(t, "only-receiver", interceptor.Funcs{})

	runFirstEvaluation(t, cli, kustoRows(nil, "only-row"), ctrlCli, rule, "Success")

	got := getDeliveryRule(t, ctrlCli, rule)
	require.Equal(t, "Success", got.Status.Status)
	require.Empty(t, got.Status.Message)
	cond := meta.FindStatusCondition(got.Status.Conditions, alertrulev1.ConditionNotificationDelivery)
	require.NotNil(t, cond)
	require.Equal(t, metav1.ConditionFalse, cond.Status)
	require.Equal(t, alertrulev1.ReasonDeliveryThrottled, cond.Reason)
	require.Equal(t, int32(1), cli.settled.Load())
	require.Zero(t, cli.PendingEvaluations())
}

func TestWorker_TransientQueryRetryStaysInOneEvaluation(t *testing.T) {
	cli := newSettlementCounter(t, func(alert.Alert) error { return nil })
	ctrlCli, rule := newDeliveryRule(t, "retried-query", interceptor.Funcs{})
	var queries atomic.Int32
	deliveredRow := kustoRows(nil, "delivered-row").queryFn
	kusto := &fakeKustoClient{queryFn: func(ctx context.Context, qc *QueryContext, handler func(context.Context, string, *QueryContext, azquery.Row) error) (error, int) {
		if queries.Add(1) == 1 {
			return remoteEntityResolutionError(), 0
		}
		return deliveredRow(ctx, qc, handler)
	}}
	exec := NewExecutor(ExecutorOpts{AlertCli: cli, KustoClient: kusto, Region: "westus2", Concurrency: 1, CtrlCli: ctrlCli})
	exec.deliveryStatus = newDeliveryStatusWriter(ctrlCli, exec.clock)
	w := exec.newWorker(rule)
	w.retryDelay = 0

	w.handleQueryResult(context.Background(), w.executeScheduledQuery(context.Background()))
	require.NoError(t, cli.Close())
	exec.CloseDeliveryStatus()

	require.Equal(t, int32(2), queries.Load())
	require.Equal(t, int32(1), cli.settled.Load(), "the retry stays in the evaluation its first attempt opened")
	require.Zero(t, cli.PendingEvaluations())
	require.Equal(t, alertrulev1.ReasonDeliveryHealthy, deliveryConditionOf(t, ctrlCli, rule).Reason)
}

func TestWorker_QueryStatusKeepsTheNewerExecution(t *testing.T) {
	// Another alerter stores a newer execution between this writer's read and its update: the
	// conflict retry must not put the older execution's fields back.
	newer := time.Date(2026, 12, 4, 12, 1, 0, 0, time.UTC)
	var raced bool
	ctrlCli, rule := newDeliveryRule(t, "query-race", interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if !raced {
				raced = true
				other := &alertrulev1.AlertRule{}
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), other); err != nil {
					return err
				}
				other.Status.LastQueryTime, other.Status.Status = metav1.NewTime(newer), "Success"
				if err := c.SubResource(sub).Update(ctx, other); err != nil {
					return err
				}
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
	older := clocktesting.NewFakeClock(newer.Add(-time.Minute))
	NewWorker(&WorkerConfig{Rule: rule, CtrlClient: ctrlCli, Clock: older}).
		updateAlertRuleStatus(context.Background(), newAlertRuleEvaluation(rule, older), "Error", "older execution failed")

	got := getDeliveryRule(t, ctrlCli, rule).Status
	require.True(t, raced)
	require.True(t, got.LastQueryTime.Time.Equal(newer), "LastQueryTime %s", got.LastQueryTime)
	require.Equal(t, "Success", got.Status)
	require.Empty(t, got.Message)
}

func TestExecutor_FanoutOversizedOnlyEvaluationEndsDeliveryFailed(t *testing.T) {
	cli := newSettlementCounter(t, func(alert.Alert) error { return nil })
	ctrlCli, rule := newDeliveryRule(t, "oversized", interceptor.Funcs{})
	kusto := &fakeKustoClient{queryFn: func(ctx context.Context, qc *QueryContext, handler func(context.Context, string, *QueryContext, azquery.Row) error) (error, int) {
		cols := azquery.Columns{testColumn(0, "Title", aztypes.String), testColumn(1, "Severity", aztypes.Long), testColumn(2, "Description", aztypes.String)}
		values := azvalue.Values{azvalue.NewString("oversized-row"), azvalue.NewLong(2), azvalue.NewString(strings.Repeat("x", alert.DefaultMaxAlertBytes))}
		return handler(ctx, "https://fakedb.mockcluster.kusto.windows.net", qc, testRow(cols, values)), 1
	}}

	runFirstEvaluation(t, cli, kusto, ctrlCli, rule, "Success")

	require.Equal(t, int32(1), cli.settled.Load())
	require.Zero(t, cli.PendingEvaluations())
	ids := cli.EndpointIDs()
	cond := deliveryConditionOf(t, ctrlCli, rule)
	require.NotNil(t, cond)
	require.Equal(t, alertrulev1.ReasonDeliveryFailed, cond.Reason)
	require.Equal(t, fmt.Sprintf("Delivery failed on %s (%s), %s (%s)", ids[0], alert.DropReasonOversized, ids[1], alert.DropReasonOversized), cond.Message)
}

func TestExecutor_FanoutQueryFailureNoticeCountsTowardItsEvaluation(t *testing.T) {
	// The query fails after one valid row, and its alert-failure notice is delivered inside the same
	// evaluation: a failed row is not hidden by the notice's 201, and a failed notice is not hidden
	// by the row's 201.
	for _, tc := range []struct {
		name      string
		rowErr    error
		noticeErr error
	}{
		{"a failed row and a delivered notice", errBadRequest, nil},
		{"a delivered row and a failed notice", nil, errBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var notices atomic.Int32
			cli := newSettlementCounter(t, func(a alert.Alert) error {
				if strings.HasPrefix(a.CorrelationID, "alert-failure/") {
					notices.Add(1)
					return tc.noticeErr
				}
				return tc.rowErr
			})
			ctrlCli, rule := newDeliveryRule(t, "failed-query", interceptor.Funcs{})

			runFirstEvaluation(t, cli, kustoRows(&NotificationValidationError{Msg: "row 2 has no Title"}, "valid-row"), ctrlCli, rule, "Error")

			require.Equal(t, int32(1), notices.Load())
			require.Equal(t, int32(1), cli.settled.Load(), "the row and the notice settle as one evaluation")
			require.Zero(t, cli.PendingEvaluations())
			cond := deliveryConditionOf(t, ctrlCli, rule)
			require.NotNil(t, cond)
			require.Equal(t, metav1.ConditionFalse, cond.Status)
			require.Equal(t, alertrulev1.ReasonDeliveryFailed, cond.Reason)
			require.Equal(t, fmt.Sprintf("Delivery failed on %s (%s)", cli.EndpointIDs()[1], alert.DropReasonPermanentError), cond.Message)
		})
	}
}

func TestWorker_StoppedEvaluationLeavesDeliveryConditionAlone(t *testing.T) {
	// The worker is stopped after the query handed one row to the endpoints. The row is delivered,
	// but the evaluation was cut off, so it must not replace the earlier failure with a healthy result.
	failed := metav1.Condition{
		Type: alertrulev1.ConditionNotificationDelivery, Status: metav1.ConditionFalse, Reason: alertrulev1.ReasonDeliveryFailed,
		Message: "Delivery failed", ObservedGeneration: 3, LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Hour)),
	}
	cli := newSettlementCounter(t, func(alert.Alert) error { return nil })
	ctrlCli, rule := newDeliveryRule(t, "stopped", interceptor.Funcs{}, failed)
	ctx, stop := context.WithCancel(context.Background())
	deliveredRow := kustoRows(nil, "delivered-row").queryFn
	kusto := &fakeKustoClient{queryFn: func(qctx context.Context, qc *QueryContext, handler func(context.Context, string, *QueryContext, azquery.Row) error) (error, int) {
		_, rows := deliveredRow(qctx, qc, handler)
		stop()
		return context.Canceled, rows
	}}
	exec := NewExecutor(ExecutorOpts{AlertCli: cli, KustoClient: kusto, Region: "westus2", Concurrency: 1, CtrlCli: ctrlCli})
	exec.deliveryStatus = newDeliveryStatusWriter(ctrlCli, exec.clock)

	exec.newWorker(rule).ExecuteQuery(ctx)
	require.NoError(t, cli.Close())
	exec.CloseDeliveryStatus()

	require.Equal(t, int32(1), cli.settled.Load())
	require.Zero(t, cli.PendingEvaluations())
	require.Equal(t, alertrulev1.ReasonDeliveryFailed, deliveryConditionOf(t, ctrlCli, rule).Reason)
}

func TestWorker_DeliveryConditionLatchesThroughEvaluationsWithoutRows(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	cli := newSettlementCounter(t, func(alert.Alert) error {
		if fail.Load() {
			return errBadRequest
		}
		return nil
	})
	defer cli.Close()
	ctrlCli, rule := newDeliveryRule(t, "latch", interceptor.Funcs{})
	kusto := kustoRows(nil, "failing-row")
	exec := NewExecutor(ExecutorOpts{AlertCli: cli, KustoClient: kusto, Region: "westus2", Concurrency: 1, CtrlCli: ctrlCli})
	exec.deliveryStatus = newDeliveryStatusWriter(ctrlCli, exec.clock)
	defer exec.CloseDeliveryStatus()
	w := exec.newWorker(rule)
	waitForReason := func(reason string) *metav1.Condition {
		var cond *metav1.Condition
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			require.Zero(c, cli.PendingEvaluations())
			cond = deliveryConditionOf(c, ctrlCli, rule)
			require.NotNil(c, cond)
			require.Equal(c, reason, cond.Reason)
		}, 5*time.Second, time.Millisecond)
		return cond
	}

	w.ExecuteQuery(context.Background())
	failed := waitForReason(alertrulev1.ReasonDeliveryFailed)
	acceptedEvalID := func() uint64 {
		exec.deliveryStatus.mu.Lock()
		defer exec.deliveryStatus.mu.Unlock()
		return exec.deliveryStatus.latest[types.NamespacedName{Namespace: rule.Namespace, Name: rule.Name}]
	}
	before := acceptedEvalID()
	require.NotZero(t, before)

	// An evaluation without rows settles inside ExecuteQuery, hands the writer nothing and leaves
	// the failure in place.
	fail.Store(false)
	kusto.queryFn = kustoRows(nil).queryFn
	w.ExecuteQuery(context.Background())
	require.Equal(t, int32(2), cli.settled.Load())
	require.Equal(t, before, acceptedEvalID())
	require.Equal(t, failed, deliveryConditionOf(t, ctrlCli, rule))

	// The next delivered row clears it.
	kusto.queryFn = kustoRows(nil, "delivered-row").queryFn
	w.ExecuteQuery(context.Background())
	require.Equal(t, metav1.ConditionTrue, waitForReason(alertrulev1.ReasonDeliveryHealthy).Status)
}

func TestWorker_StartupResetsDeliveryFailureOfOlderGeneration(t *testing.T) {
	failedAt := func(generation int64) metav1.Condition {
		return metav1.Condition{
			Type: alertrulev1.ConditionNotificationDelivery, Status: metav1.ConditionFalse, Reason: alertrulev1.ReasonDeliveryFailed,
			Message: "Delivery failed", ObservedGeneration: generation, LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Hour)),
		}
	}
	for _, tc := range []struct {
		name        string
		previous    metav1.Condition
		criteria    map[string][]string
		olderWorker bool // the worker was loaded from the generation before the live one
		wantReason  string
	}{
		{"a failure of an older generation is reset", failedAt(2), nil, false, alertrulev1.ReasonDeliveryPending},
		{"a failure of the current generation stays", failedAt(3), nil, false, alertrulev1.ReasonDeliveryFailed},
		{"a worker whose criteria do not match leaves it", failedAt(2), map[string][]string{"region": {"elsewhere"}}, false, alertrulev1.ReasonDeliveryFailed},
		{"a worker of an older generation leaves it", failedAt(1), nil, true, alertrulev1.ReasonDeliveryFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrlCli, rule := newDeliveryRule(t, "reset", interceptor.Funcs{}, tc.previous)
			rule.Criteria = tc.criteria
			rule.LastQueryTime = time.Now() // no evaluation is due during the test
			if tc.olderWorker {
				rule.Generation--
			}
			w := NewWorker(&WorkerConfig{Rule: rule, Tags: map[string]string{"region": "westus2"}, KustoClient: kustoRows(nil), AlertClient: &fakeAlerter{}, CtrlClient: ctrlCli})
			w.Run(context.Background())
			w.Close()

			cond := deliveryConditionOf(t, ctrlCli, rule)
			require.Equal(t, tc.wantReason, cond.Reason)
			if tc.wantReason == alertrulev1.ReasonDeliveryPending {
				require.Equal(t, metav1.ConditionUnknown, cond.Status)
				require.Equal(t, rule.Generation, cond.ObservedGeneration)
			}
			// The cached criteria match belongs to the worker's generation, never to a newer one.
			criteria := meta.FindStatusCondition(getDeliveryRule(t, ctrlCli, rule).Status.Conditions, alertrulev1.ConditionCriteria)
			require.Equal(t, !tc.olderWorker, criteria != nil)
		})
	}
}

func TestDeliveryCondition_RollsUpEndpoints(t *testing.T) {
	healthy := alert.EndpointDeliveryOutcome{EndpointID: "https://a.example/hook", Attempted: true}
	throttled := alert.EndpointDeliveryOutcome{EndpointID: "https://b.example/hook", Attempted: true, Throttled: true}
	failed := alert.EndpointDeliveryOutcome{EndpointID: "https://c.example/hook", Attempted: true, FailureReason: alert.DropReasonOverflow}
	idle := alert.EndpointDeliveryOutcome{EndpointID: "https://d.example/hook"}

	for _, tc := range []struct {
		name        string
		summary     alert.EvalDeliverySummary
		wantReason  string
		wantMessage string
	}{
		{"every endpoint delivered", alert.EvalDeliverySummary{Endpoints: []alert.EndpointDeliveryOutcome{healthy, idle}},
			alertrulev1.ReasonDeliveryHealthy, "Every endpoint accepted the notifications"},
		{"one endpoint throttled", alert.EvalDeliverySummary{Endpoints: []alert.EndpointDeliveryOutcome{healthy, throttled}},
			alertrulev1.ReasonDeliveryThrottled, "HTTP 429 from https://b.example/hook"},
		{"a failure outranks a throttle", alert.EvalDeliverySummary{Endpoints: []alert.EndpointDeliveryOutcome{throttled, failed}},
			alertrulev1.ReasonDeliveryFailed, "Delivery failed on https://c.example/hook (overflow); HTTP 429 from https://b.example/hook"},
		{"nothing attempted", alert.EvalDeliverySummary{Endpoints: []alert.EndpointDeliveryOutcome{idle}}, "", ""},
		{"cut off by shutdown before any endpoint failed", alert.EvalDeliverySummary{Aborted: true, Endpoints: []alert.EndpointDeliveryOutcome{healthy}}, "", ""},
		{"a failure before shutdown still counts", alert.EvalDeliverySummary{Aborted: true, Endpoints: []alert.EndpointDeliveryOutcome{healthy, failed}},
			alertrulev1.ReasonDeliveryFailed, "Delivery failed on https://c.example/hook (overflow)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cond, ok := deliveryCondition(tc.summary)
			require.Equal(t, tc.wantReason != "", ok)
			require.Equal(t, tc.wantReason, cond.Reason)
			require.Equal(t, tc.wantMessage, cond.Message)
		})
	}

	many := alert.EvalDeliverySummary{}
	for i := range 40 {
		many.Endpoints = append(many.Endpoints, alert.EndpointDeliveryOutcome{
			EndpointID: fmt.Sprintf("https://hook-%02d.example/hook", i), Attempted: true, FailureReason: alert.DropReasonRetriesExhausted,
		})
	}
	cond, ok := deliveryCondition(many)
	require.True(t, ok)
	require.Len(t, cond.Message, 512)
	require.True(t, strings.HasSuffix(cond.Message, "..."))
}

func TestDeliveryStatusWriter_Guards(t *testing.T) {
	failedSummary := func(evalID uint64) alert.EvalDeliverySummary {
		return alert.EvalDeliverySummary{EvalID: evalID, Endpoints: []alert.EndpointDeliveryOutcome{
			{EndpointID: "https://hook.example/hook", Attempted: true, FailureReason: alert.DropReasonPermanentError},
		}}
	}
	healthySummary := func(evalID uint64) alert.EvalDeliverySummary {
		return alert.EvalDeliverySummary{EvalID: evalID, Endpoints: []alert.EndpointDeliveryOutcome{{EndpointID: "https://hook.example/hook", Attempted: true}}}
	}

	t.Run("an older evaluation never overwrites a newer one", func(t *testing.T) {
		ctrlCli, rule := newDeliveryRule(t, "stale-eval", interceptor.Funcs{})
		w := newDeliveryStatusWriter(ctrlCli, clock.RealClock{})
		w.submit(rule, failedSummary(5))
		w.submit(rule, healthySummary(4))
		w.Close()
		require.Equal(t, alertrulev1.ReasonDeliveryFailed, deliveryConditionOf(t, ctrlCli, rule).Reason)
	})

	t.Run("a recreated rule or a newer generation is left alone", func(t *testing.T) {
		for _, stale := range []func(*rules.Rule){
			func(r *rules.Rule) { r.UID = "deleted-rule-uid" },
			func(r *rules.Rule) { r.Generation-- },
		} {
			ctrlCli, rule := newDeliveryRule(t, "stale-object", interceptor.Funcs{})
			stale(rule)
			w := newDeliveryStatusWriter(ctrlCli, clock.RealClock{})
			w.submit(rule, failedSummary(1))
			w.Close()
			require.Nil(t, deliveryConditionOf(t, ctrlCli, rule))
		}
	})

	t.Run("submit after Close is a no-op", func(t *testing.T) {
		ctrlCli, rule := newDeliveryRule(t, "after-close", interceptor.Funcs{})
		w := newDeliveryStatusWriter(ctrlCli, clock.RealClock{})
		w.Close()
		w.submit(rule, failedSummary(1))
		w.Close()
		require.Nil(t, deliveryConditionOf(t, ctrlCli, rule))
	})

	t.Run("a failed write is not tried again or kept, and the next result is written", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var gets atomic.Int32
			ctrlCli, rule := newDeliveryRule(t, "failed-write", interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if gets.Add(1) == 1 {
						return fmt.Errorf("API server unavailable")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			w := newDeliveryStatusWriter(ctrlCli, clock.RealClock{})
			defer w.Close()
			w.submit(rule, failedSummary(1))
			// Wait for the writer to be idle after the failed write, and again after an evaluation without rows.
			synctest.Wait()
			w.submit(rule, alert.EvalDeliverySummary{EvalID: 2})
			synctest.Wait()
			w.mu.Lock()
			kept := len(w.pending)
			w.mu.Unlock()
			require.Equal(t, int32(1), gets.Load(), "the failed write is not tried again")
			require.Zero(t, kept, "nor kept to be tried later")
			w.submit(rule, healthySummary(3))
			w.Close()
			require.Equal(t, int32(2), gets.Load())
			require.Equal(t, alertrulev1.ReasonDeliveryHealthy, deliveryConditionOf(t, ctrlCli, rule).Reason)
		})
	})

	t.Run("Close gives the writes left one shared budget", func(t *testing.T) {
		var gets atomic.Int32
		ctrlCli, _ := newDeliveryRule(t, "close-budget", interceptor.Funcs{
			Get: func(ctx context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
				gets.Add(1)
				<-ctx.Done() // an API server that does not answer
				return ctx.Err()
			},
		})
		w := newDeliveryStatusWriter(ctrlCli, clock.RealClock{})
		w.closeBudget = 10 * time.Millisecond
		for i, name := range []string{"rule-a", "rule-b", "rule-c"} {
			w.submit(&rules.Rule{Namespace: "delivery-ns", Name: name}, failedSummary(uint64(i+1)))
		}
		require.Eventually(t, func() bool { return gets.Load() == 1 }, 5*time.Second, time.Millisecond)
		start := time.Now()
		w.Close()
		require.Less(t, time.Since(start), time.Second, "one budget for all writes, not one per write")
		require.Equal(t, int32(1), gets.Load(), "no write starts once the first one has used the budget up")
		require.Equal(t, 2, w.unwritten, "Close counts the results it had no budget left to write")
	})

	t.Run("Close does not count a result that a newer one replaced", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var gets atomic.Int32
			release := make(chan struct{})
			blocked := make(chan string, 1)
			ctrlCli, _ := newDeliveryRule(t, "close-count", interceptor.Funcs{
				Get: func(ctx context.Context, _ client.WithWatch, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
					if gets.Add(1) == 1 {
						<-release
						return fmt.Errorf("API server unavailable")
					}
					blocked <- key.Name
					<-ctx.Done() // an API server that does not answer
					return ctx.Err()
				},
			})
			w := newDeliveryStatusWriter(ctrlCli, clock.RealClock{})
			named := func(name string) *rules.Rule { return &rules.Rule{Namespace: "delivery-ns", Name: name} }
			w.submit(named("rule-c"), failedSummary(1))
			synctest.Wait() // the writer is busy with rule-c, so rule-a and rule-b wait as one batch
			w.submit(named("rule-a"), failedSummary(1))
			w.submit(named("rule-b"), failedSummary(1))
			close(release)
			synctest.Wait()
			// The write the batch started first is blocked, and a newer result replaces the other one.
			other := map[string]string{"rule-a": "rule-b", "rule-b": "rule-a"}[<-blocked]
			w.submit(named(other), failedSummary(2))
			w.Close()
			require.Equal(t, 1, w.unwritten, "only the newer result of the other rule is counted")
		})
	})

	t.Run("a write is dropped when a newer evaluation settles during its conflict retry", func(t *testing.T) {
		var w *deliveryStatusWriter
		var rule *rules.Rule
		var ctrlCli client.Client
		var updates int
		var stored []string
		accepted := make(chan struct{})
		ctrlCli, rule = newDeliveryRule(t, "superseded", interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if updates++; updates == 1 {
					w.submit(rule, healthySummary(2))
					close(accepted)
					return apierrors.NewConflict(schema.GroupResource{Resource: "alertrules"}, obj.GetName(), fmt.Errorf("changed"))
				}
				stored = append(stored, meta.FindStatusCondition(obj.(*alertrulev1.AlertRule).Status.Conditions, alertrulev1.ConditionNotificationDelivery).Reason)
				return c.SubResource(sub).Update(ctx, obj, opts...)
			},
		})
		w = newDeliveryStatusWriter(ctrlCli, clock.RealClock{})
		w.submit(rule, failedSummary(1))
		select {
		case <-accepted:
		case <-time.After(5 * time.Second):
			t.Fatal("the first write never reached the API server")
		}
		w.Close()
		require.Equal(t, []string{alertrulev1.ReasonDeliveryHealthy}, stored)
	})

	// Each status writer retries a 409 on a fresh read, so what the other writer stored first survives.
	t.Run("a conflict is retried without clobbering the other writer", func(t *testing.T) {
		for _, tc := range []struct {
			writer     string
			otherWrite func(*alertrulev1.AlertRule)
			write      func(client.Client, *rules.Rule)
			wantStatus string
			wantReason string
		}{
			{
				writer:     "delivery condition",
				otherWrite: func(r *alertrulev1.AlertRule) { r.Status.Status = "Success" },
				write: func(ctrlCli client.Client, rule *rules.Rule) {
					w := newDeliveryStatusWriter(ctrlCli, clock.RealClock{})
					w.submit(rule, healthySummary(1))
					w.Close()
				},
				wantStatus: "Success",
				wantReason: alertrulev1.ReasonDeliveryHealthy,
			},
			{
				writer: "query status",
				otherWrite: func(r *alertrulev1.AlertRule) {
					meta.SetStatusCondition(&r.Status.Conditions, metav1.Condition{Type: alertrulev1.ConditionNotificationDelivery, Status: metav1.ConditionFalse, Reason: alertrulev1.ReasonDeliveryFailed, Message: "Delivery failed"})
				},
				write: func(ctrlCli client.Client, rule *rules.Rule) {
					fakeClock := clocktesting.NewFakeClock(time.Now())
					NewWorker(&WorkerConfig{Rule: rule, CtrlClient: ctrlCli, Clock: fakeClock}).
						updateAlertRuleStatus(context.Background(), newAlertRuleEvaluation(rule, fakeClock), "Error", "query failed")
				},
				wantStatus: "Error",
				wantReason: alertrulev1.ReasonDeliveryFailed,
			},
		} {
			var updates atomic.Int32
			ctrlCli, rule := newDeliveryRule(t, "conflict", interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if updates.Add(1) == 1 {
						other := &alertrulev1.AlertRule{}
						if err := c.Get(ctx, client.ObjectKeyFromObject(obj), other); err != nil {
							return err
						}
						tc.otherWrite(other)
						if err := c.SubResource(sub).Update(ctx, other); err != nil {
							return err
						}
					}
					return c.SubResource(sub).Update(ctx, obj, opts...)
				},
			})
			tc.write(ctrlCli, rule)

			got := getDeliveryRule(t, ctrlCli, rule)
			require.Equal(t, int32(2), updates.Load(), tc.writer)
			require.Equal(t, tc.wantStatus, got.Status.Status, tc.writer)
			cond := meta.FindStatusCondition(got.Status.Conditions, alertrulev1.ConditionNotificationDelivery)
			require.NotNil(t, cond, tc.writer)
			require.Equal(t, tc.wantReason, cond.Reason, tc.writer)
		}
	})
}

func TestExecutor_DeliveryStatusWriterNeedsOpenAndKubernetesClient(t *testing.T) {
	cli := newSettlementCounter(t, func(alert.Alert) error { return nil })
	ctrlCli, rule := newDeliveryRule(t, "run-once", interceptor.Funcs{})
	exec := NewExecutor(ExecutorOpts{AlertCli: cli, KustoClient: kustoRows(nil, "row"), RuleStore: &sliceRuleStore{rules: []*rules.Rule{rule}}, Concurrency: 1, CtrlCli: ctrlCli})
	exec.RunOnce(context.Background())
	require.NoError(t, cli.Close())
	require.Nil(t, exec.deliveryStatus, "RunOnce starts no writer")
	require.Equal(t, int32(1), cli.settled.Load())
	require.Zero(t, cli.PendingEvaluations())
	require.Nil(t, deliveryConditionOf(t, ctrlCli, rule))

	noKube := NewExecutor(ExecutorOpts{AlertCli: cli, KustoClient: kustoRows(nil), RuleStore: &sliceRuleStore{}, Concurrency: 1})
	require.NoError(t, noKube.Open(context.Background()))
	require.Nil(t, noKube.deliveryStatus, "no writer without a Kubernetes client")
	require.NoError(t, noKube.Close())
	noKube.CloseDeliveryStatus()
}
