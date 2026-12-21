package collector

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	stdhttp "net/http"
	"net/http/pprof"
	"regexp"
	"time"

	"buf.build/gen/go/opentelemetry/opentelemetry/bufbuild/connect-go/opentelemetry/proto/collector/metrics/v1/metricsv1connect"
	"github.com/Azure/adx-mon/collector/metadata"
	metricsHandler "github.com/Azure/adx-mon/collector/metrics"
	"github.com/Azure/adx-mon/collector/otlp"
	"github.com/Azure/adx-mon/ingestor/cluster"
	"github.com/Azure/adx-mon/metrics"
	"github.com/Azure/adx-mon/pkg/debug"
	"github.com/Azure/adx-mon/pkg/http"
	"github.com/Azure/adx-mon/pkg/ingestpolicy"
	"github.com/Azure/adx-mon/pkg/k8s"
	"github.com/Azure/adx-mon/pkg/logger"
	"github.com/Azure/adx-mon/pkg/prompb"
	"github.com/Azure/adx-mon/pkg/remote"
	"github.com/Azure/adx-mon/pkg/service"
	"github.com/Azure/adx-mon/pkg/wal"
	"github.com/Azure/adx-mon/storage"
	"github.com/Azure/adx-mon/transform"
	connect "github.com/bufbuild/connect-go"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type Service struct {
	opts           *ServiceOpts
	storageBackend storage.Backend
	health         *cluster.Health

	cancel context.CancelFunc

	// metricsSvc is the internal metrics component for collector specific metrics.
	metricsSvc metricsHandler.Service

	// podInformer is the pod informer for pod discovery.
	podInformer k8s.PodInformerInterface

	// workerSvcs are the collection services that can be opened and closed.
	workerSvcs []service.Component

	// httpServers is the shared HTTP servers for the collector.  The logs and metrics services are registered with these servers.
	httpServers []*http.HttpServer

	// store is the local WAL store.
	store storage.Store

	// scraper is the metrics scraper that scrapes metrics from the local node.
	scraper *Scraper

	// httpHandlers are the write endpoints that receive from Prometheus and Otel clients over HTTP.
	httpHandlers []*http.HttpHandler

	// grpcHandlers are the write endpoints that receive calls over GRPC
	grpcHandlers []*http.GRPCHandler

	// batcher is the component that batches metrics and logs for transferring to ingestor.
	batcher cluster.Batcher

	// replicator is the component that replicates metrics and logs to the ingestor.
	replicator service.Component
}

// DefaultTransferBatchSize is the size at which the segments of a table are sent to the ingestor as a batch.
const DefaultTransferBatchSize = 4 * 1024 * 1024

func (o *ServiceOpts) transferBatchSize() int64 {
	if o.TransferBatchSize > 0 {
		return o.TransferBatchSize
	}
	return DefaultTransferBatchSize
}

// maxTransferRetryDelay is the longest the collector stops sending to the ingestor after consecutive failed transfers,
// and the longest a table's batches back off.  While the ingestor is down a retry costs one failed request per
// collector, so it is kept short to start draining the backlog soon after the ingestor is back.
const maxTransferRetryDelay = 10 * time.Second

// DefaultMaxTransferSize bounds the size of one transfer made by merging a table's waiting batches.  It matches the
// ingestor's default max-transfer-size.
const DefaultMaxTransferSize = 100 * 1024 * 1024

func (o *ServiceOpts) maxTransferSize() int64 {
	if o.MaxTransferSize > 0 {
		return o.MaxTransferSize
	}
	return DefaultMaxTransferSize
}

// replicatorOpts returns the options of the replicator that sends the collector's segments to the ingestor.
func (o *ServiceOpts) replicatorOpts(partitioner cluster.MetricPartitioner, health cluster.PeerHealthReporter, remover cluster.SegmentRemover) cluster.ReplicatorOpts {
	return cluster.ReplicatorOpts{
		Hostname:                     o.NodeName,
		Partitioner:                  partitioner,
		Health:                       health,
		SegmentRemover:               remover,
		InsecureSkipVerify:           o.InsecureSkipVerify,
		MaxTransferConcurrency:       o.MaxTransferConcurrency,
		DisableGzip:                  o.DisableGzip,
		QueuedReservedWorkersPercent: o.QueuedReservedWorkersPercent,
		TransferLatency:              metrics.CollectorTransferLatency,
		MaxBatchSegments:             o.MaxBatchSegments,
		MaxTransferSize:              o.maxTransferSize(),
		TransferMaxIdleConnsPerHost:  o.TransferMaxIdleConnsPerHost,
		TransferIdleConnTimeout:      o.TransferIdleConnTimeout,
	}
}

type ServiceOpts struct {
	ListenAddr     string
	NodeName       string
	Endpoint       string
	StorageBackend storage.Backend

	KubeNode *metadata.KubeNode

	// PodInformer is the pod informer used for discovery (optional)
	PodInformer k8s.PodInformerInterface

	// LogCollectionHandlers is the list of log collection handlers
	LogCollectionHandlers []LogCollectorOpts
	// HttpLogCollectionHandlers is the list of log collection handlers with HTTP endpoints
	HttpLogCollectorOpts []HttpLogCollectorOpts
	// PromMetricsHandlers is the list of prom-remote handlers
	PromMetricsHandlers []PrometheusRemoteWriteHandlerOpts
	// OtlpMetricsHandlers is the list of oltp metrics handlers
	OtlpMetricsHandlers []OtlpMetricsHandlerOpts
	// Scraper is the options for the prom scraper
	Scraper *ScraperOpts

	// Labels to lift to columns
	LiftLabels []string

	AddAttributes  map[string]string
	LiftAttributes []string
	LiftResources  []string

	// InsecureSkipVerify skips the verification of the remote write endpoint certificate chain and host name.
	InsecureSkipVerify bool

	TLSCertFile string
	TLSKeyFile  string

	// MaxBatchSize is the maximum number of samples to send in a single batch.
	MaxBatchSize int

	// MaxSegmentAge is the maximum time allowed before a segment is rolled over.
	MaxSegmentAge time.Duration

	// MaxSegmentSize is the maximum size allowed for a segment before it is rolled over.
	MaxSegmentSize int64

	// MaxDiskUsage is the max size in bytes to use for segment store.  If this value is exceeded, writes
	// will be rejected until space is freed.  A value of 0 means no max usage.
	MaxDiskUsage int64

	// MaxSegmentCount is the maximum number of segments files allowed on disk before signaling back-pressure.
	MaxSegmentCount      int64
	MaxTableDiskUsage    int64
	MaxTableSegmentCount int64
	DisableTableLimits   bool
	EnforceTableLimits   bool
	TableLimits          []wal.TableLimit

	// StorageDir is the directory where the WAL will be stored
	StorageDir string

	// EnablePprof enables pprof endpoints.
	EnablePprof bool

	// Region is a location identifier
	Region string

	MaxConnections int

	// WALFlushInterval is the interval at which the WAL segment is flushed to disk.  A higher value results in
	// better disk IO and less CPU usage but has a greater risk of data loss in the event of a crash.  A lower
	// value results in more frequent disk IO and higher CPU usage but less data loss in the event of a crash.
	// The default is 100ms and the value must be greater than 0.
	WALFlushInterval time.Duration

	// MaxTransferConcurrency is the maximum number of concurrent transfers to the ingestor.
	MaxTransferConcurrency int

	// MaxBatchSegments is the maximum number of segments to include when transferring segments in a batch.  The segments
	// are merged into a new segment.  A higher number takes longer to combine on the sending size and increases the
	// size of segments on the receiving size.  A lower number creates more batches and high remote transfer calls.  If
	// not specified, the default is 25.
	MaxBatchSegments int

	// TransferBatchSize is the size at which the segments of a table are sent to the ingestor as a batch.  When zero,
	// it is DefaultTransferBatchSize.
	TransferBatchSize int64

	// MaxTransferSize bounds the bytes of one transfer made by merging a table's batches that wait for a transfer
	// worker.  When zero, it is DefaultMaxTransferSize.
	MaxTransferSize int64

	// DisableGzip disables gzip compression for the transfer endpoint.
	DisableGzip bool

	// Realtime configures realtime ingestion.  When nil or without realtime tables, all tables are queued.
	Realtime *RealtimeOpts

	// QueuedReservedWorkersPercent is the percentage of transfer workers reserved for queued batches.
	QueuedReservedWorkersPercent int

	// TransferMaxIdleConnsPerHost controls the maximum number of idle HTTP connections per host used for segment
	// transfers to the ingestor. Zero uses the existing default of 5. The total connection cap per host remains 5, so
	// values above 5 do not retain additional connections.
	TransferMaxIdleConnsPerHost int

	// TransferIdleConnTimeout is how long an idle HTTP connection used for segment transfers to the ingestor is kept
	// alive. Zero uses the existing default of 90 seconds.
	TransferIdleConnTimeout time.Duration
}

// DefaultMaxDiskUsage is the max disk usage when ServiceOpts.MaxDiskUsage is not set.
const DefaultMaxDiskUsage int64 = 10 * 1024 * 1024 * 1024

// RealtimeOpts configures realtime ingestion in the collector.
type RealtimeOpts struct {
	// Policy assigns ingestion priorities to tables.
	Policy *ingestpolicy.Policy

	// MaxSegmentAge is the max age of realtime WAL segments before they are rotated.
	MaxSegmentAge time.Duration

	// MaxBatchLatency is the max time a closed realtime segment waits to be batched before it is transferred.
	MaxBatchLatency time.Duration
	// LogBatchWait is the pod-tail batch wait for realtime destinations.
	LogBatchWait time.Duration

	// MaxBatchBytes is the max size of a realtime transfer batch in WAL bytes.
	MaxBatchBytes int64

	// ReservedDiskBytes is disk space reserved for realtime segments.
	ReservedDiskBytes int64
}

// enabled returns true if realtime tables are configured.
func (o *RealtimeOpts) enabled() bool {
	return o != nil && o.Policy.HasRealtime()
}

type OtlpMetricsHandlerOpts struct {
	// Optional. Path is the path where the OTLP/HTTP handler will be registered.
	Path string
	// Optional. GrpcPort is the port where the metrics OTLP/GRPC handler will listen.
	GrpcPort int
	// RequestTimeout is the maximum duration for an OTLP metrics request.
	RequestTimeout time.Duration

	MetricOpts MetricsHandlerOpts
}

type PrometheusRemoteWriteHandlerOpts struct {
	// Path is the path where the handler will be registered.
	Path string
	// RequestTimeout is the maximum duration for a remote write request.
	RequestTimeout time.Duration

	MetricOpts MetricsHandlerOpts
}

const httpWriteTimeoutGrace = time.Second

func requestWriteTimeout(baseline, requestTimeout time.Duration) time.Duration {
	if requestTimeout > 0 {
		return max(baseline, requestTimeout+httpWriteTimeoutGrace)
	}
	return baseline
}

func httpWriteTimeout(enablePprof bool, handlers []*http.HttpHandler) time.Duration {
	writeTimeout := 30 * time.Second
	if enablePprof {
		writeTimeout = 60 * time.Second
	}

	for _, handler := range handlers {
		writeTimeout = requestWriteTimeout(writeTimeout, handler.Timeout)
	}

	return writeTimeout
}

func requestTimeoutInterceptor(timeout time.Duration) connect.Interceptor {
	return connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if timeout <= 0 {
				return next(ctx, req)
			}

			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			response, err := next(ctx, req)
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, connect.NewError(connect.CodeDeadlineExceeded, ctx.Err())
			}
			return response, err
		}
	})
}

type MetricsHandlerOpts struct {
	AddLabels map[string]string

	// DropLabels is a map of metric names regexes to label name regexes.  When both match, the label will be dropped.
	DropLabels map[*regexp.Regexp]*regexp.Regexp

	// DropMetrics is a slice of regexes that drops metrics when the metric name matches.  The metric name format
	// should match the Prometheus naming style before the metric is translated to a Kusto table name.
	DropMetrics []*regexp.Regexp

	KeepMetrics []*regexp.Regexp

	KeepMetricsLabelValues map[*regexp.Regexp]*regexp.Regexp

	// DisableMetricsForwarding disables the forwarding of metrics to the remote write endpoint.
	DisableMetricsForwarding bool
	DefaultDropMetrics       bool

	RemoteWriteClients []remote.RemoteWriteClient

	DynamicLabeler metadata.MetricLabeler
}

func (o MetricsHandlerOpts) RequestTransformer() *transform.RequestTransformer {
	return &transform.RequestTransformer{
		AddLabels:                 o.AddLabels,
		DropLabels:                o.DropLabels,
		DropMetrics:               o.DropMetrics,
		KeepMetrics:               o.KeepMetrics,
		KeepMetricsWithLabelValue: o.KeepMetricsLabelValues,
		DefaultDropMetrics:        o.DefaultDropMetrics,
		DynamicLabeler:            o.DynamicLabeler,
	}
}

func NewService(opts *ServiceOpts) (*Service, error) {
	backend := opts.StorageBackend
	if backend == "" {
		backend = storage.BackendADX
	}

	maxSegmentAge := 30 * time.Second
	if opts.MaxSegmentAge.Seconds() > 0 {
		maxSegmentAge = opts.MaxSegmentAge
	}

	maxSegmentSize := int64(1024 * 1024)
	if opts.MaxSegmentSize > 0 {
		maxSegmentSize = opts.MaxSegmentSize
	}

	maxSegmentCount := int64(10000)
	if opts.MaxSegmentCount > 0 {
		maxSegmentCount = opts.MaxSegmentCount
	}

	maxDiskUsage := DefaultMaxDiskUsage
	if opts.MaxDiskUsage > 0 {
		maxDiskUsage = opts.MaxDiskUsage
	}

	// The collector sends everything to a single load-balanced endpoint and has no local fallback, so a transient
	// failure is retried quickly instead of stopping all transfers for the full UnhealthyTimeout.
	health := cluster.NewHealth(cluster.HealthOpts{
		UnhealthyTimeout:        maxTransferRetryDelay,
		InitialUnhealthyTimeout: time.Second,
		MaxSegmentCount:         maxSegmentCount,
		MaxDiskUsage:            maxDiskUsage,
	})

	budgetOpts, err := wal.ResolveAdmissionWithEnforcement(wal.Usage{Bytes: maxDiskUsage, Segments: maxSegmentCount}, opts.MaxTableDiskUsage, opts.MaxTableSegmentCount, opts.DisableTableLimits, opts.EnforceTableLimits, opts.TableLimits)
	if err != nil {
		return nil, err
	}
	if opts.Realtime.enabled() {
		// Admission replaces the repository's disk checks, so it must also
		// hold back the space reserved for realtime tables.
		budgetOpts.Policy = opts.Realtime.Policy
		budgetOpts.RealtimeReservedBytes = opts.Realtime.ReservedDiskBytes
	}

	storeOpts := storage.StoreOpts{
		StorageDir:       opts.StorageDir,
		SegmentMaxAge:    maxSegmentAge,
		SegmentMaxSize:   maxSegmentSize,
		MaxDiskUsage:     maxDiskUsage,
		Admission:        wal.NewAdmission(budgetOpts),
		MetricComponent:  "collector",
		Backend:          backend,
		LiftedLabels:     opts.LiftLabels,
		LiftedAttributes: opts.LiftAttributes,
		LiftedResources:  opts.LiftResources,
		WALFlushInterval: opts.WALFlushInterval,
	}
	var realtimeBatch cluster.RealtimeBatchOpts
	if opts.Realtime.enabled() {
		storeOpts.Policy = opts.Realtime.Policy
		storeOpts.Realtime = wal.RotationPolicy{SegmentMaxAge: opts.Realtime.MaxSegmentAge}
		storeOpts.RealtimeReservedDiskBytes = opts.Realtime.ReservedDiskBytes
		realtimeBatch = cluster.RealtimeBatchOpts{
			MaxBatchLatency: opts.Realtime.MaxBatchLatency,
			MaxBatchBytes:   opts.Realtime.MaxBatchBytes,
		}
	}
	store := storage.NewLocalStore(storeOpts)

	var httpHandlers []*http.HttpHandler
	var grpcHandlers []*http.GRPCHandler
	workerSvcs := []service.Component{}
	if opts.KubeNode != nil {
		workerSvcs = append(workerSvcs, opts.KubeNode)
	}

	for _, handlerOpts := range opts.PromMetricsHandlers {
		metricsProxySvc := metricsHandler.NewHandler(metricsHandler.HandlerOpts{
			Path:               handlerOpts.Path,
			RequestTransformer: handlerOpts.MetricOpts.RequestTransformer(),
			RequestWriters:     append(handlerOpts.MetricOpts.RemoteWriteClients, &StoreRequestWriter{store}),
			HealthChecker:      health,
		})
		httpHandlers = append(httpHandlers, &http.HttpHandler{
			Path:    handlerOpts.Path,
			Handler: metricsProxySvc.HandleReceive,
			Timeout: handlerOpts.RequestTimeout,
		})
	}

	for _, handlerOpts := range opts.OtlpMetricsHandlers {
		writer := otlp.NewOltpMetricWriter(otlp.OltpMetricWriterOpts{
			RequestTransformer:       handlerOpts.MetricOpts.RequestTransformer(),
			Clients:                  append(handlerOpts.MetricOpts.RemoteWriteClients, &StoreRemoteClient{store}),
			MaxBatchSize:             opts.MaxBatchSize,
			DisableMetricsForwarding: handlerOpts.MetricOpts.DisableMetricsForwarding,
			HealthChecker:            health,
		})
		oltpMetricsService := otlp.NewMetricsService(writer, handlerOpts.Path, handlerOpts.GrpcPort)
		if handlerOpts.Path != "" {
			httpHandlers = append(httpHandlers, &http.HttpHandler{
				Path:    handlerOpts.Path,
				Handler: oltpMetricsService.Handler,
				Timeout: handlerOpts.RequestTimeout,
			})
		}

		if handlerOpts.GrpcPort > 0 {
			path, handler := metricsv1connect.NewMetricsServiceHandler(
				oltpMetricsService,
				connect.WithInterceptors(requestTimeoutInterceptor(handlerOpts.RequestTimeout)),
			)

			grpcHandlers = append(grpcHandlers, &http.GRPCHandler{
				Port:    handlerOpts.GrpcPort,
				Path:    path,
				Handler: handler,
				Timeout: handlerOpts.RequestTimeout,
			})
		}
	}

	var (
		replicator            service.Component
		transferQueue         chan *cluster.Batch
		realtimeTransferQueue chan *cluster.Batch
		partitioner           cluster.MetricPartitioner
	)
	if opts.Endpoint != "" {
		// This is a static partitioner that forces all entries to be assigned to the remote endpoint.
		partitioner = remotePartitioner{
			host: "remote",
			addr: opts.Endpoint,
		}

		r, err := cluster.NewReplicator(opts.replicatorOpts(partitioner, health, store))
		if err != nil {
			return nil, fmt.Errorf("failed to create replicator: %w", err)
		}
		transferQueue = r.TransferQueue()
		realtimeTransferQueue = r.RealtimeTransferQueue()
		replicator = r
	} else {
		partitioner = remotePartitioner{
			host: "remote",
			addr: "http://remotehost:1234",
		}

		r := cluster.NewFakeReplicator()
		transferQueue = r.TransferQueue()
		realtimeTransferQueue = r.RealtimeTransferQueue()
		replicator = r
	}

	// Create collector-specific WAL segment metrics lazily to avoid exposing ingestor metrics
	collectorSegmentsTotal, collectorSegmentsSizeBytes, collectorSegmentsMaxAge := metrics.NewCollectorSegmentMetrics()

	batcher, err := cluster.NewBatcher(cluster.BatcherOpts{
		StorageDir:              opts.StorageDir,
		MaxSegmentAge:           time.Minute,
		Partitioner:             partitioner,
		Segmenter:               store.Index(),
		Usage:                   store,
		MinUploadSize:           opts.transferBatchSize(),
		MaxBatchSegments:        opts.MaxBatchSegments,
		MaxRetryDelay:           maxTransferRetryDelay,
		MaxTableBatches:         max(10, opts.MaxTransferConcurrency*2),
		UploadQueue:             transferQueue,
		TransferQueue:           transferQueue,
		RealtimeUploadQueue:     realtimeTransferQueue,
		RealtimeTransferQueue:   realtimeTransferQueue,
		Realtime:                realtimeBatch,
		PeerHealthReporter:      health,
		SegmentsCountMetric:     collectorSegmentsTotal,
		SegmentsSizeBytesMetric: collectorSegmentsSizeBytes,
		SegmentsMaxAgeMetric:    collectorSegmentsMaxAge,

		SegmentsSizeByPriorityMetric: metrics.NewCollectorSegmentSizeByPriorityMetric(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create batcher: %w", err)
	}

	health.QueueSizer = &storeQueueSizer{Batcher: batcher, store: store}

	var scraper *Scraper
	if opts.Scraper != nil {
		scraperOpts := opts.Scraper
		scraperOpts.RemoteClients = append(scraperOpts.RemoteClients, &StoreRemoteClient{store})
		scraperOpts.HealthChecker = health

		scraper = NewScraper(opts.Scraper)
	}

	// Store the informer reference for cleanup during Close()
	podInformer := opts.PodInformer

	for _, handlerOpts := range opts.LogCollectionHandlers {
		svc, err := handlerOpts.Create(store)
		if err != nil {
			return nil, fmt.Errorf("failed to create log collection service: %w", err)
		}

		workerSvcs = append(workerSvcs, svc)
	}

	for _, handlerOpts := range opts.HttpLogCollectorOpts {
		svc, httpHandler, err := handlerOpts.CreateHTTPSvc(store, health)
		if err != nil {
			return nil, fmt.Errorf("failed to create log collection service: %w", err)
		}
		workerSvcs = append(workerSvcs, svc)
		httpHandlers = append(httpHandlers, httpHandler)
	}

	svc := &Service{
		opts:           opts,
		storageBackend: backend,
		health:         health,
		metricsSvc: metricsHandler.NewService(metricsHandler.ServiceOpts{
			Region:           opts.Region,
			PeerHealthReport: health,
		}),
		store:        store,
		scraper:      scraper,
		podInformer:  podInformer,
		workerSvcs:   workerSvcs,
		httpHandlers: httpHandlers,
		grpcHandlers: grpcHandlers,
		batcher:      batcher,
		replicator:   replicator,
	}

	return svc, nil
}

type storeQueueSizer struct {
	cluster.Batcher
	store *storage.LocalStore
}

func (s *storeQueueSizer) SegmentsSize() int64  { return s.store.Size() }
func (s *storeQueueSizer) SegmentsTotal() int64 { return s.store.SegmentCount() }

func (s *Service) Open(ctx context.Context) error {
	ctx, s.cancel = context.WithCancel(ctx)

	if err := s.store.Open(ctx); err != nil {
		return fmt.Errorf("failed to open wal store: %w", err)
	}

	if err := s.metricsSvc.Open(ctx); err != nil {
		return fmt.Errorf("failed to open metrics service: %w", err)
	}

	for _, workerSvc := range s.workerSvcs {
		if err := workerSvc.Open(ctx); err != nil {
			return fmt.Errorf("failed to open worker service: %w", err)
		}
	}

	if err := s.replicator.Open(ctx); err != nil {
		return err
	}

	if err := s.batcher.Open(ctx); err != nil {
		return err
	}

	if s.scraper != nil {
		if err := s.scraper.Open(ctx); err != nil {
			return err
		}
	}

	listenerFunc := plaintextListenerFunc()
	if s.opts.TLSCertFile != "" && s.opts.TLSKeyFile != "" {
		logger.Infof("TLS enabled for listeners")
		cert, err := tls.LoadX509KeyPair(s.opts.TLSCertFile, s.opts.TLSKeyFile)
		if err != nil {
			return fmt.Errorf("failed to load cert and key: %w", err)
		}
		listenerFunc = tlsListenerFunc(cert)
	}

	s.httpServers = []*http.HttpServer{}

	listener, err := listenerFunc(s.opts.ListenAddr)
	if err != nil {
		return err
	}

	opts := &http.ServerOpts{
		MaxConns:     s.opts.MaxConnections,
		WriteTimeout: httpWriteTimeout(s.opts.EnablePprof, s.httpHandlers),
		Listener:     listener,
	}

	primaryHttp := http.NewServer(opts)

	primaryHttp.RegisterHandler("/metrics", promhttp.Handler())
	primaryHttp.RegisterHandlerFunc("/readyz", s.HandleReady)
	primaryHttp.RegisterHandlerFunc("/debug/store", s.HandleDebugStore)
	if s.opts.EnablePprof {
		primaryHttp.RegisterHandlerFunc("/debug/pprof/", pprof.Index)
		primaryHttp.RegisterHandlerFunc("/debug/pprof/cmdline", pprof.Cmdline)
		primaryHttp.RegisterHandlerFunc("/debug/pprof/profile", pprof.Profile)
		primaryHttp.RegisterHandlerFunc("/debug/pprof/symbol", pprof.Symbol)
		primaryHttp.RegisterHandlerFunc("/debug/pprof/trace", pprof.Trace)
	}

	for _, handler := range s.httpHandlers {
		primaryHttp.RegisterHandler(handler.Path, handler.WithTimeout())
	}
	s.httpServers = append(s.httpServers, primaryHttp)

	for _, handler := range s.grpcHandlers {
		listener, err := listenerFunc(fmt.Sprintf(":%d", handler.Port))
		if err != nil {
			return err
		}
		server := http.NewServer(&http.ServerOpts{
			MaxConns:     s.opts.MaxConnections,
			WriteTimeout: requestWriteTimeout(30*time.Second, handler.Timeout),
			Listener:     listener,
		})
		server.RegisterHandler(handler.Path, handler.Handler)
		s.httpServers = append(s.httpServers, server)
	}

	for _, httpServer := range s.httpServers {
		if err := httpServer.Open(ctx); err != nil {
			return err
		}
		logger.Infof("Started %s", httpServer)
	}

	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				metrics.CollectorHealthCheck.WithLabelValues(s.opts.Region).Set(1)
			}
		}
	}()

	return nil
}

func (s *Service) Close() error {
	if s.scraper != nil {
		s.scraper.Close()
	}

	s.metricsSvc.Close()
	for _, workerSvc := range s.workerSvcs {
		workerSvc.Close()
	}
	s.cancel()
	for _, httpServer := range s.httpServers {
		httpServer.Close()
	}
	s.batcher.Close()
	s.replicator.Close()
	s.store.Close()
	if closer, ok := s.podInformer.(service.Component); ok {
		closer.Close()
	}
	return nil
}

func (s *Service) HandleReady(w stdhttp.ResponseWriter, r *stdhttp.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")

	unhealthyReason := ""
	if s.health != nil {
		unhealthyReason = s.health.UnhealthyReason()
	}

	if unhealthyReason == "" {
		w.WriteHeader(stdhttp.StatusOK)
		fmt.Fprintf(w, "status=ok backend=%s\n", s.storageBackend)
		return
	}

	w.WriteHeader(stdhttp.StatusServiceUnavailable)
	fmt.Fprintf(w, "status=not_ready reason=%s backend=%s\n", unhealthyReason, s.storageBackend)
}

func (s *Service) HandleDebugStore(w stdhttp.ResponseWriter, r *stdhttp.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")

	if _, err := fmt.Fprintf(w, "backend=%s\n", s.storageBackend); err != nil {
		logger.Errorf("failed to write backend header: %s", err)
		return
	}

	if debugWriter, ok := s.store.(debug.DebugWriter); ok {
		if err := debugWriter.WriteDebug(w); err != nil {
			logger.Errorf("failed to write store debug info: %s", err)
		}
	}
}

func tlsListenerFunc(cert tls.Certificate) func(addr string) (net.Listener, error) {
	return func(addr string) (net.Listener, error) {
		listener, err := tls.Listen("tcp", addr, &tls.Config{
			Certificates: []tls.Certificate{cert},
		})
		if err != nil {
			return listener, fmt.Errorf("failed to create listener: %w", err)
		}

		return listener, nil
	}
}

func plaintextListenerFunc() func(addr string) (net.Listener, error) {
	return func(addr string) (net.Listener, error) {
		listener, err := net.Listen("tcp", addr)
		if err != nil {
			return listener, fmt.Errorf("failed to create listener: %w", err)
		}

		return listener, nil
	}
}

// remotePartitioner is a Partitioner that always returns the same owner that forces a remove transfer.
type remotePartitioner struct {
	host, addr string
}

func (f remotePartitioner) Owner(bytes []byte) (string, string) {
	return f.host, f.addr
}

type StoreRequestWriter struct {
	store storage.Store
}

func (s *StoreRequestWriter) Write(ctx context.Context, req *prompb.WriteRequest) error {
	return s.store.WriteTimeSeries(ctx, req)
}

func (s *StoreRequestWriter) CloseIdleConnections() {
}

type StoreRemoteClient struct {
	store storage.Store
}

func (s *StoreRemoteClient) Write(ctx context.Context, wr *prompb.WriteRequest) error {
	return s.store.WriteTimeSeries(ctx, wr)
}

func (s *StoreRemoteClient) CloseIdleConnections() {
}
