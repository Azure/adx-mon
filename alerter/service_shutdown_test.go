package alerter

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/adx-mon/alerter/alert"
	"github.com/Azure/adx-mon/alerter/engine"
	alertrulev1 "github.com/Azure/adx-mon/api/v1"
	azerrors "github.com/Azure/azure-kusto-go/azkustodata/errors"
	azquery "github.com/Azure/azure-kusto-go/azkustodata/query"
	aztypes "github.com/Azure/azure-kusto-go/azkustodata/types"
	azvalue "github.com/Azure/azure-kusto-go/azkustodata/value"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestCloseCleansUpAfterHTTPShutdownTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	oldGrace := httpShutdownGrace
	httpShutdownGrace = 20 * time.Millisecond
	defer func() { httpShutdownGrace = oldGrace }()

	alertSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer alertSrv.Close()

	l, err := NewService(&AlerterOpts{Dev: true, Port: port, AlertAddr: alertSrv.URL, Concurrency: 1, KustoEndpoints: map[string]string{"fake": "http://fake.endpoint"}})
	require.NoError(t, err)
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	l.alertHandler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
	})
	require.NoError(t, l.Open(context.Background()))
	require.Eventually(t, func() bool {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", fmt.Sprint(port)), 50*time.Millisecond)
		if err != nil {
			return false
		}
		conn.Close()
		return true
	}, 2*time.Second, time.Millisecond)
	t.Cleanup(func() {
		if l.httpServer != nil {
			_ = l.httpServer.Close()
		}
	})
	url := fmt.Sprintf("http://127.0.0.1:%d/alerts", port)
	requestDone := make(chan struct{})
	go func() {
		defer close(requestDone)
		client := &http.Client{Timeout: 2 * time.Second}
		resp, err := client.Get(url)
		if err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not start")
	}
	err = l.Close()
	require.Error(t, err)
	require.True(t, errors.Is(err, context.DeadlineExceeded), "shutdown timeout should be returned")
	conn, dialErr := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", fmt.Sprint(port)), 100*time.Millisecond)
	if dialErr == nil {
		conn.Close()
		t.Fatal("server still accepts connections after failed shutdown")
	}
	<-requestDone
}

// TestCloseDrainPersistsDeliveryFailure shuts the whole service down while a webhook takes 46 s to
// reject a notification. The rejection settles inside the drain, so the AlertRule ends with
// NotificationDelivery DeliveryFailed, and its status, the delivery log and /metrics name the webhook
// by the same opaque ID without exposing the address or alert content.
func TestCloseDrainPersistsDeliveryFailure(t *testing.T) {
	var logs lockedBuffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prevLogger)

	const webhookURL = "http://hookuser:HOOK_PASSWORD@webhook.example:8080/services/HOOK_PATH_SECRET?sig=HOOK_QUERY_SECRET"

	scheme := runtime.NewScheme()
	require.NoError(t, alertrulev1.AddToScheme(scheme))
	rule := &alertrulev1.AlertRule{
		Namespace: "shutdown-ns", Name: "slow-hook", UID: "slow-hook-uid", Generation: 1,
		Spec: alertrulev1.AlertRuleSpec{Database: "fakedb", Interval: metav1.Duration{Duration: time.Hour}, Query: "Metrics", Destination: "icm://owning-team"},
	}
	ctrlCli := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&alertrulev1.AlertRule{}).WithObjects(rule).Build()
	getRule := func(t require.TestingT) *alertrulev1.AlertRule {
		got := &alertrulev1.AlertRule{}
		require.NoError(t, ctrlCli.Get(context.Background(), types.NamespacedName{Namespace: rule.Namespace, Name: rule.Name}, got))
		return got
	}

	l, err := NewService(&AlerterOpts{Region: "westus2", AlertAddrs: []string{webhookURL}, Concurrency: 1,
		KustoEndpoints: map[string]string{"fakedb": "http://fake.endpoint"}, CtrlCli: ctrlCli})
	require.NoError(t, err)

	// Swap in a webhook that answers when the test says so and a Kusto client that returns one row.
	fakeClock := clocktesting.NewFakeClock(time.Now())
	posted, answer := make(chan struct{}), make(chan struct{})
	l.alertCli, err = alert.NewFanoutClient([]string{webhookURL}, alert.WithConcurrency(1), alert.WithClock(fakeClock),
		alert.WithSender(webhookFunc(func(context.Context, string, alert.Alert) error {
			close(posted)
			<-answer
			return fmt.Errorf("private sender detail: %s: %w", webhookURL, &alert.StatusError{StatusCode: http.StatusBadRequest})
		})))
	require.NoError(t, err)
	endpointID := l.alertCli.EndpointIDs()[0]
	require.NotEmpty(t, endpointID)
	l.executor = engine.NewExecutor(engine.ExecutorOpts{AlertCli: l.alertCli, KustoClient: oneRowKusto{}, RuleStore: l.ruleStore,
		Region: "westus2", Concurrency: 1, CtrlCli: ctrlCli})

	require.NoError(t, l.Open(context.Background()))
	select {
	case <-posted:
	case <-time.After(5 * time.Second):
		t.Fatal("the notification was not posted")
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		require.Equal(c, "Success", getRule(c).Status.Status)
	}, 5*time.Second, time.Millisecond)
	closeDone := make(chan error, 1)
	go func() { closeDone <- l.Close() }()
	require.Eventually(t, l.alertCli.Closed, 5*time.Second, time.Millisecond)
	fakeClock.Step(46 * time.Second)
	select {
	case err := <-closeDone:
		t.Fatalf("Close returned before the in-flight POST answered: %v", err)
	default:
	}
	close(answer)
	select {
	case err := <-closeDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not finish after the POST answered")
	}

	got := getRule(t)
	cond := meta.FindStatusCondition(got.Status.Conditions, alertrulev1.ConditionNotificationDelivery)
	require.NotNil(t, cond, "the failure that settled during the drain is persisted")
	require.Equal(t, metav1.ConditionFalse, cond.Status)
	require.Equal(t, alertrulev1.ReasonDeliveryFailed, cond.Reason)
	require.Equal(t, fmt.Sprintf("Delivery failed on %s (%s)", endpointID, alert.DropReasonPermanentError), cond.Message)

	// The service's /metrics route, read after the failure was recorded.
	scrape := httptest.NewRecorder()
	l.httpMux().ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Equal(t, http.StatusOK, scrape.Code)
	require.Contains(t, scrape.Body.String(), fmt.Sprintf(`adxmon_alerter_rule_notification_failures_total{endpoint=%q,name="slow-hook",namespace="shutdown-ns",reason="permanent_error"}`, endpointID))

	require.Contains(t, logs.String(), endpointID)
	for _, secret := range []string{"hookuser", "HOOK_PASSWORD", "webhook.example", "HOOK_PATH_SECRET", "HOOK_QUERY_SECRET", "slow-hook-row", "private sender detail"} {
		require.NotContains(t, logs.String(), secret)
		require.NotContains(t, cond.Message, secret)
		require.NotContains(t, scrape.Body.String(), secret)
	}
	require.Zero(t, l.alertCli.PendingEvaluations())
}

func TestShutdownBudgetFitsInsideGracePeriod(t *testing.T) {
	require.Less(t, alert.DefaultRequestTimeout, alert.DefaultDrainTimeout,
		"per-request timeout must stay below drain timeout so an in-flight POST can finish during shutdown")

	for _, drain := range []time.Duration{
		0,
		alert.DefaultDrainTimeout,
		15 * time.Second,
		90 * time.Second,
		1500 * time.Millisecond,
	} {
		effectiveDrain := drain
		if effectiveDrain <= 0 {
			effectiveDrain = alert.DefaultDrainTimeout
		}
		// Independently sum every sequential bounded phase in Alerter.Close so omitting a phase fails the test.
		expectedBudget := effectiveDrain + engine.DeliveryStatusCloseBudget + DefaultHTTPShutdownGrace
		budget := ShutdownBudget(drain)
		require.Equal(t, expectedBudget, budget)

		grace := time.Duration(TerminationGracePeriodSeconds(drain)) * time.Second
		require.Less(t, expectedBudget, grace, "shutdown budget (%s) must stay below grace period (%s) for drain=%s", expectedBudget, grace, drain)
		require.GreaterOrEqual(t, grace-expectedBudget, ShutdownHeadroom,
			"grace period (%s) must leave at least %s headroom above shutdown budget (%s)", grace, ShutdownHeadroom, expectedBudget)
	}

	for _, bad := range []time.Duration{-time.Second, 15 * time.Second, alert.DefaultRequestTimeout} {
		_, err := NewService(&AlerterOpts{
			Region:         "westus2",
			AlertAddrs:     []string{"http://webhook.example:8080"},
			KustoEndpoints: map[string]string{"fakedb": "http://fake.endpoint"},
			DrainTimeout:   bad,
		})
		require.ErrorContains(t, err, "drain timeout must be greater than")
	}

	svc, err := NewService(&AlerterOpts{
		Dev:            true,
		Region:         "westus2",
		AlertAddrs:     []string{"http://webhook.example:8080"},
		Concurrency:    1,
		DrainTimeout:   90 * time.Second,
		KustoEndpoints: map[string]string{"fakedb": "http://fake.endpoint"},
	})
	require.NoError(t, err)
	require.Equal(t, 90*time.Second, svc.alertCli.DrainTimeout())
}

type webhookFunc func(ctx context.Context, endpoint string, a alert.Alert) error

func (f webhookFunc) Create(ctx context.Context, endpoint string, a alert.Alert) error {
	return f(ctx, endpoint, a)
}

type oneRowKusto struct{}

func (oneRowKusto) Endpoint(db string) string { return "https://" + db + ".kusto.example" }

func (oneRowKusto) Query(ctx context.Context, qc *engine.QueryContext, fn func(context.Context, string, *engine.QueryContext, azquery.Row) error) (error, int) {
	cols := azquery.Columns{azquery.NewColumn(0, "Title", aztypes.String), azquery.NewColumn(1, "Severity", aztypes.Long)}
	table := azquery.NewBaseTable(azquery.NewBaseDataset(ctx, azerrors.OpQuery, "QueryResult"), 0, "", "QueryResult", "QueryResult", cols)
	return fn(ctx, "https://fakedb.kusto.example", qc, azquery.NewRow(table, 0, azvalue.Values{azvalue.NewString("slow-hook-row"), azvalue.NewLong(2)})), 1
}

func (oneRowKusto) AvailableDatabases() []string { return []string{"fakedb"} }

func (oneRowKusto) FindCaseInsensitiveMatch(string) string { return "" }

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Clone(b.buf.String())
}
