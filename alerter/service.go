package alerter

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/pprof"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Azure/adx-mon/alerter/alert"
	"github.com/Azure/adx-mon/alerter/engine"
	alertermetrics "github.com/Azure/adx-mon/alerter/metrics"
	"github.com/Azure/adx-mon/alerter/multikustoclient"
	"github.com/Azure/adx-mon/metrics"
	"github.com/Azure/adx-mon/pkg/logger"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Azure/adx-mon/alerter/rules"
)

type AlerterOpts struct {
	Dev            bool
	KustoEndpoints map[string]string
	Region         string
	AlertAddr      string
	AlertAddrs     []string
	Cloud          string
	Port           int
	Concurrency    int
	EnablePprof    bool

	Tags map[string]string

	// MaxNotifications is the maximum number of notifications to send per rule.
	MaxNotifications int

	// DrainTimeout is the maximum time Close waits for queued and in-flight alert notifications to
	// drain before cancelling remaining workers. Zero uses alert.DefaultDrainTimeout.
	DrainTimeout time.Duration

	// Managed Identity options
	MSIID       string
	MSIResource string

	// Application Token options
	KustoToken string

	CtrlCli client.Client
}

// share with executor or fine for both to define privately?
type ruleStore interface {
	Rules() []*rules.Rule
	Open(context.Context) error
	Close() error
}

type Alerter struct {
	clients  map[string]KustoClient
	alertCli *alert.FanoutClient
	opts     *AlerterOpts

	wg         sync.WaitGroup
	executor   *engine.Executor
	ctx        context.Context
	closeFn    context.CancelFunc
	CtrlCli    client.Client
	ruleStore  ruleStore
	metrics    alertermetrics.Service
	httpServer *http.Server

	// goroutines accounts for the goroutines started in Open (the HTTP server
	// listener and the health-check ticker) so Close can wait for them to finish.
	goroutines sync.WaitGroup

	alertHandler http.Handler
}

type KustoClient interface{ Endpoint() string }

const (
	// DefaultHTTPShutdownGrace is the timeout Close gives the HTTP server to shut down cleanly.
	DefaultHTTPShutdownGrace = 5 * time.Second

	// ShutdownHeadroom reserves time for stopping query workers, closing background services, and
	// process exit inside the pod's termination grace period.
	ShutdownHeadroom = 10 * time.Second
)

var httpShutdownGrace = DefaultHTTPShutdownGrace

// ShutdownBudget returns the sum of the bounded shutdown deadlines run sequentially in Close:
// notification drain, delivery-status flush, and HTTP server shutdown.
func ShutdownBudget(drainTimeout time.Duration) time.Duration {
	if drainTimeout <= 0 {
		drainTimeout = alert.DefaultDrainTimeout
	}
	return drainTimeout + engine.DeliveryStatusCloseBudget + DefaultHTTPShutdownGrace
}

// TerminationGracePeriodSeconds returns a Kubernetes pod terminationGracePeriodSeconds that fits
// ShutdownBudget plus ShutdownHeadroom, rounded up to whole seconds.
func TerminationGracePeriodSeconds(drainTimeout time.Duration) int64 {
	total := ShutdownBudget(drainTimeout) + ShutdownHeadroom
	return int64((total + time.Second - 1) / time.Second)
}

type lintClientFactory func(opts *AlerterOpts) (engine.Client, error)

func NewService(opts *AlerterOpts) (*Alerter, error) {
	ruleStore := rules.NewStore(rules.StoreOpts{
		Region:  opts.Region,
		CtrlCli: opts.CtrlCli,
	})

	l := &Alerter{
		opts:      opts,
		CtrlCli:   opts.CtrlCli,
		ruleStore: ruleStore,
		clients:   make(map[string]KustoClient),
	}

	if opts.MSIID != "" {
		logger.Infof("Using MSI ID=%s", opts.MSIID)
	}

	authConfigure, err := multikustoclient.GetAuth(multikustoclient.MsiAuth(opts.MSIID), multikustoclient.TokenAuth("https://kusto.kusto.windows.net", opts.KustoToken), multikustoclient.DefaultAuth())
	if err != nil {
		return nil, fmt.Errorf("failed to get auth: %w", err)
	}
	kclient, err := multikustoclient.New(opts.KustoEndpoints, authConfigure, opts.MaxNotifications)
	if err != nil {
		return nil, err
	}

	if opts.CtrlCli == nil {
		logger.Warnf("No kusto endpoints provided, using fake kusto clients")
		fakeRule := &rules.Rule{
			Namespace: "fake-namespace",
			Name:      "FakeRule",
			Database:  "FakeDB",
			Interval:  time.Minute,
			Query:     `UnderlayNodeInfo | where Region == ParamRegion | limit 1 | project Title="test"`,
		}
		l.clients[fakeRule.Database] = fakeKustoClient{endpoint: "http://fake.endpoint"}
		ruleStore.Register(fakeRule)
	}

	addrs, useFakeHandler, err := resolveAlertAddrs(opts)
	if err != nil {
		return nil, err
	}
	if useFakeHandler {
		logger.Warnf("No alert address provided, using fake alert handler")
		l.alertHandler = fakeAlertHandler()
		opts.AlertAddr = fmt.Sprintf("http://localhost:%d", opts.Port)
		addrs = []string{opts.AlertAddr}
	}

	workers := opts.Concurrency
	if workers == 0 {
		workers = alert.DefaultWorkersPerEndpoint
	}
	workers = max(1, workers)

	drainTimeout := opts.DrainTimeout
	if drainTimeout == 0 {
		drainTimeout = alert.DefaultDrainTimeout
	}
	if drainTimeout <= alert.DefaultRequestTimeout {
		return nil, fmt.Errorf("drain timeout must be greater than %s", alert.DefaultRequestTimeout)
	}

	alertCli, err := alert.NewFanoutClient(
		addrs,
		alert.WithTimeout(alert.DefaultRequestTimeout),
		alert.WithDrainTimeout(drainTimeout),
		alert.WithConcurrency(workers),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create alert client: %w", err)
	}
	l.alertCli = alertCli

	executor := engine.NewExecutor(
		engine.ExecutorOpts{
			AlertCli:    alertCli,
			AlertAddr:   opts.AlertAddr,
			Region:      opts.Region,
			Tags:        opts.Tags,
			Concurrency: opts.Concurrency,
			KustoClient: kclient,
			RuleStore:   ruleStore,
			CtrlCli:     opts.CtrlCli,
		})

	l.executor = executor
	l.metrics = alertermetrics.NewService()
	return l, nil
}

func Lint(ctx context.Context, opts *AlerterOpts, path string) error {
	return runLint(ctx, opts, path, newLintKustoClient)
}

func newLintKustoClient(opts *AlerterOpts) (engine.Client, error) {
	authConfigure, err := multikustoclient.GetAuth(multikustoclient.MsiAuth(opts.MSIID), multikustoclient.TokenAuth("https://kusto.kusto.windows.net", opts.KustoToken), multikustoclient.DefaultAuth())
	if err != nil {
		return nil, fmt.Errorf("failed to get auth: %w", err)
	}

	kclient, err := multikustoclient.New(opts.KustoEndpoints, authConfigure, opts.MaxNotifications)
	if err != nil {
		return nil, err
	}
	return kclient, nil
}

func runLint(ctx context.Context, opts *AlerterOpts, path string, newClient lintClientFactory) error {
	ruleStore, err := rules.FromPath(path, opts.Region)
	if err != nil {
		return err
	}

	logger.Infof("Linting rules from path=%s", path)

	lint := NewLinter()

	failedCriteriaCount := 0
	for _, rule := range ruleStore.Rules() {
		_, err := rule.Matches(opts.Tags)
		if err != nil {
			failedCriteriaCount++
			logger.Errorf("Rule '%s/%s' failed to evaluate criteria: %v", rule.Namespace, rule.Name, err)
		}
	}

	kclient, err := newClient(opts)
	if err != nil {
		return err
	}
	executor := engine.NewExecutor(engine.ExecutorOpts{
		AlertCli:    lint,
		AlertAddr:   "http://fake.microsoft.com",
		Concurrency: opts.Concurrency,
		KustoClient: kclient,
		RuleStore:   ruleStore,
		Region:      opts.Region,
		Tags:        opts.Tags,
		CtrlCli:     nil, // No Kubernetes client for linting
	})

	executor.RunOnce(ctx)
	if lint.HasFailedQueries() || failedCriteriaCount > 0 {
		return lint.Err()
	}
	lint.Log()
	return nil
}

func (l *Alerter) Open(ctx context.Context) error {
	l.ctx, l.closeFn = context.WithCancel(ctx)

	logger.Infof("Starting adx-mon alerter")

	if err := l.ruleStore.Open(ctx); err != nil {
		return fmt.Errorf("failed to open rule store: %w", err)
	}
	if err := l.metrics.Open(ctx); err != nil {
		return fmt.Errorf("failed to open metrics service: %w", err)
	}
	if err := l.alertCli.Open(context.Background()); err != nil {
		return fmt.Errorf("failed to open alert client: %w", err)
	}

	if err := l.executor.Open(l.ctx); err != nil {
		_ = l.alertCli.Close()
		return fmt.Errorf("failed to open executor: %w", err)
	}

	l.httpServer = &http.Server{
		Addr:              fmt.Sprintf(":%d", l.opts.Port),
		Handler:           l.httpMux(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	l.goroutines.Add(1)
	go func() {
		defer l.goroutines.Done()
		logger.Infof("Listening at :%d", l.opts.Port)
		if err := l.httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}()

	l.goroutines.Add(1)
	go func() {
		defer l.goroutines.Done()
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-l.ctx.Done():
				return
			case <-ticker.C:
				metrics.AlerterHealthCheck.WithLabelValues(l.opts.Region).Set(1)
			}
		}
	}()

	return nil
}

func (l *Alerter) httpMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	if l.opts.EnablePprof {
		mux.HandleFunc("/debug/pprof/", pprof.Index)
		mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	}
	if l.alertHandler != nil {
		mux.Handle("/alerts", l.alertHandler)
	}
	return mux
}

func (l *Alerter) Close() error {
	if l.closeFn != nil {
		l.closeFn()
	}
	var errs []error

	if err := l.executor.Close(); err != nil {
		errs = append(errs, fmt.Errorf("failed to close executor: %w", err))
	}
	if err := l.alertCli.Close(); err != nil {
		errs = append(errs, fmt.Errorf("failed to close alert client: %w", err))
	}
	// Only after the drain above, so delivery outcomes that settled during it can still reach AlertRule status.
	l.executor.CloseDeliveryStatus()

	// Shut down the HTTP server so the listener stops accepting connections and
	// the bound port is released before the remaining components are torn down.
	if l.httpServer != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), httpShutdownGrace)
		if err := l.httpServer.Shutdown(shutdownCtx); err != nil {
			errs = append(errs, fmt.Errorf("failed to shut down http server: %w", err))
			if closeErr := l.httpServer.Close(); closeErr != nil {
				errs = append(errs, fmt.Errorf("force-close http server: %w", closeErr))
			}
		}
		cancel()
	}

	if err := l.metrics.Close(); err != nil {
		errs = append(errs, fmt.Errorf("failed to close metrics service: %w", err))
	}
	if err := l.ruleStore.Close(); err != nil {
		errs = append(errs, fmt.Errorf("failed to close rule store: %w", err))
	}

	// Wait for the listener and health-check ticker goroutines to finish.
	l.goroutines.Wait()
	return errors.Join(errs...)
}

func resolveAlertAddrs(opts *AlerterOpts) ([]string, bool, error) {
	if len(opts.AlertAddrs) == 0 && opts.AlertAddr == "" {
		return nil, true, nil
	}

	raw := make([]string, 0, len(opts.AlertAddrs)+1)
	raw = append(raw, opts.AlertAddrs...)
	if opts.AlertAddr != "" {
		raw = append(raw, opts.AlertAddr)
	}

	seen := make(map[string]struct{}, len(raw))
	deduped := make([]string, 0, len(raw))
	for _, entry := range raw {
		ep, err := alert.ParseBaseEndpoint(entry)
		if err != nil {
			return nil, false, fmt.Errorf("invalid alerter-address: %w", err)
		}
		if _, exists := seen[ep.URL]; exists {
			continue
		}
		seen[ep.URL] = struct{}{}
		deduped = append(deduped, strings.TrimSpace(entry))
	}
	return deduped, false, nil
}
