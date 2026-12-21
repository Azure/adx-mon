package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Azure/adx-mon/collector/logs/sources/tail/sourceparse"
	"github.com/Azure/adx-mon/collector/logs/transforms"
	"github.com/Azure/adx-mon/collector/logs/transforms/parser"
	"github.com/Azure/adx-mon/collector/scrapetls"
	"github.com/Azure/adx-mon/pkg/wal"
	"github.com/Azure/adx-mon/storage"
	"github.com/siderolabs/go-kmsg"
)

var (
	homedir         string
	validColumnName = regexp.MustCompile(`^[a-zA-Z0-9]+$`)
)

const (
	DefaultRequestTimeoutSeconds = 15
	MaxRequestTimeoutSeconds     = 5 * 60
)

func init() {
	homedir = os.Getenv("HOME")
	if homedir == "" {
		hd, err := os.UserHomeDir()
		if err != nil {
			homedir = os.TempDir()
		}
		homedir = hd
	}

	homedir = fmt.Sprintf("%s/.adx-mon/collector", homedir)
	DefaultConfig.StorageDir = homedir
}

var DefaultConfig = Config{
	Endpoint:                     "https://ingestor.adx-mon.svc.cluster.local.",
	MaxBatchSize:                 5000,
	WALFlushIntervalMilliSeconds: 100,
	ListenAddr:                   ":8080",
	StorageDir:                   homedir,
	StorageBackend:               "adx",
	PrometheusScrape: &PrometheusScrape{
		StaticScrapeTarget:    []*ScrapeTarget{},
		ScrapeIntervalSeconds: 30,
	},

	PrometheusRemoteWrite: []*PrometheusRemoteWrite{
		{
			Path:      "/remote_write",
			AddLabels: make(map[string]string),
		},
	},
	OtelLog: &OtelLog{
		AddAttributes: make(map[string]string),
	},
	OtelMetric: []*OtelMetric{
		{
			Path:      "/v1/metrics",
			AddLabels: make(map[string]string),
		},
	},
	HostLog: []*HostLog{
		{
			StaticFileTargets: []*TailTarget{},
			JournalTargets:    []*JournalTarget{},
			AddAttributes:     make(map[string]string),
		},
	},
}

type Config struct {
	Endpoint           string            `toml:"endpoint,omitempty" comment:"Ingestor URL to send collected telemetry."`
	Kubeconfig         string            `toml:"kube-config,omitempty" comment:"Path to kubernetes client config file. If not set, in-cluster config is used for node metadata and pod discovery."`
	KubeletDiscovery   *KubeletDiscovery `toml:"kubelet-discovery,omitempty" comment:"Optional: Kubelet-based pod discovery configuration.\nWhen present, uses kubelet polling instead of Kubernetes API watch.\nReduces API server load."`
	InsecureSkipVerify bool              `toml:"insecure-skip-verify,omitempty" comment:"Skip TLS verification."`
	ListenAddr         string            `toml:"listen-addr,omitempty" comment:"Address to listen on for endpoints."`
	Region             string            `toml:"region,omitempty" comment:"Region is a location identifier."`
	TLSKeyFile         string            `toml:"tls-key-file,omitempty" comment:"Optional path to the TLS key file."`
	TLSCertFile        string            `toml:"tls-cert-file,omitempty" comment:"Optional path to the TLS cert bundle file."`
	StorageBackend     string            `toml:"storage-backend,omitempty" comment:"Storage backend used for WAL segments. Valid values: adx, clickhouse."`

	MaxConnections                 int              `toml:"max-connections,omitempty" comment:"Maximum number of connections to accept."`
	MaxBatchSize                   int              `toml:"max-batch-size,omitempty" comment:"Maximum number of samples to send in a single batch."`
	MaxSegmentAgeSeconds           int              `toml:"max-segment-age-seconds,omitempty" comment:"Max segment agent in seconds."`
	MaxSegmentSize                 int64            `toml:"max-segment-size,omitempty" comment:"Maximum segment size in bytes."`
	MaxSegmentCount                int64            `toml:"max-segment-count,omitempty" comment:"Maximum segment files allowed before signaling back-pressure. Defaults to 10000 when omitted or nonpositive."`
	MaxDiskUsage                   int64            `toml:"max-disk-usage,omitempty" comment:"Maximum allowed size in bytes of all segments on disk."`
	MaxTableDiskUsage              int64            `toml:"max-table-disk-usage,omitempty" comment:"Maximum WAL bytes per normalized database/table. Defaults to 10% of max-disk-usage."`
	MaxTableSegmentCount           int64            `toml:"max-table-segment-count,omitempty" comment:"Maximum active and closed WAL files per table. Defaults to 10% of max-segment-count."`
	DisableTableLimits             bool             `toml:"disable-table-limits,omitempty" comment:"Disable default table quotas; explicit table-limits still apply."`
	EnforceTableLimits             bool             `toml:"enforce-table-limits,omitempty" comment:"Reject writes that exceed a table budget. When false (default) budgets are only measured and reported so limits can be sized from real traffic."`
	TableLimits                    []wal.TableLimit `toml:"table-limits,omitempty" comment:"Overrides for normalized database/table backlog budgets."`
	WALFlushIntervalMilliSeconds   int              `toml:"wal-flush-interval-ms,omitempty" comment:"Interval to flush the WAL. (default 100)"`
	MaxTransferConcurrency         int              `toml:"max-transfer-concurrency,omitempty" comment:"Maximum number of concurrent transfers."`
	TransferMaxIdleConnsPerHost    int              `toml:"transfer-max-idle-conns-per-host,omitempty" comment:"Maximum idle HTTP connections per host for Collector segment transfers to the ingestor. Zero uses the default of 5. The total connection cap per host remains 5, so values above 5 do not retain additional connections."`
	TransferIdleConnTimeoutSeconds int64            `toml:"transfer-idle-conn-timeout-seconds,omitempty" comment:"Maximum time in seconds to keep an idle HTTP connection for Collector segment transfers to the ingestor. Zero uses the default of 90 seconds."`
	MaxBatchSegments               int              `toml:"max-batch-segments,omitempty" comment:"Maximum segments of a table sent to the ingestor in one transfer. (default 25)"`
	TransferBatchSize              int64            `toml:"transfer-batch-size,omitempty" comment:"Size in bytes at which the segments of a table are sent to the ingestor in one transfer. Keep it below the ingestor's max-transfer-size. (default 4194304)"`
	MaxTransferSize                int64            `toml:"max-transfer-size,omitempty" comment:"Maximum size in bytes of one transfer made by merging the batches of a table that wait to be sent. (default 104857600)"`

	StorageDir  string `toml:"storage-dir,omitempty" comment:"Storage directory for the WAL and log cursors."`
	EnablePprof bool   `toml:"enable-pprof,omitempty" comment:"Enable pprof endpoints."`

	// These are global config options that apply to all endpoints.
	DefaultDropMetrics        *bool             `toml:"default-drop-metrics,omitempty" comment:"Default to dropping all metrics.  Only metrics matching a keep rule will be kept."`
	AddLabels                 map[string]string `toml:"add-labels,omitempty" comment:"Global Key/value pairs of labels to add to all metrics."`
	DropLabels                map[string]string `toml:"drop-labels,omitempty" comment:"Global labels to drop if they match a metrics regex in the format <metrics regex>=<label name>. These are dropped from all metrics collected by this agent"`
	DropMetrics               []string          `toml:"drop-metrics,omitempty" comment:"Global Regexes of metrics to drop."`
	KeepMetrics               []string          `toml:"keep-metrics,omitempty" comment:"Global Regexes of metrics to keep."`
	KeepMetricsWithLabelValue []LabelMatcher    `toml:"keep-metrics-with-label-value,omitempty" comment:"Global Regexes of metrics to keep if they have the given label and value. These are kept from all metrics collected by this agent"`
	LiftLabels                []*LiftLabel      `toml:"lift-labels,omitempty" comment:"Global labels to lift from the metric to top level columns"`

	DisableMetricsForwarding bool `toml:"disable-metrics-forwarding,omitempty" comment:"Disable metrics forwarding to endpoints."`
	DisableGzip              bool `toml:"disable-gzip,omitempty" comment:"Disable gzip compression for transferring segments."`

	// These are global config options that apply to all endpoints.
	AddAttributes  map[string]string `toml:"add-attributes,omitempty" comment:"Key/value pairs of attributes to add to all logs."`
	LiftAttributes []string          `toml:"lift-attributes,omitempty" comment:"Attributes lifted from the Body field and added to Attributes."`
	LiftResources  []*LiftResource   `toml:"lift-resources,omitempty" comment:"Fields lifted from the Resource and added as top level columns."`

	PrometheusScrape      *PrometheusScrape        `toml:"prometheus-scrape,omitempty" comment:"Defines a prometheus format endpoint scraper."`
	PrometheusRemoteWrite []*PrometheusRemoteWrite `toml:"prometheus-remote-write,omitempty" comment:"Defines a prometheus remote write endpoint."`
	OtelLog               *OtelLog                 `toml:"otel-log,omitempty" comment:"Defines an OpenTelemetry log endpoint. Accepts OTLP/HTTP."`
	OtelMetric            []*OtelMetric            `toml:"otel-metric,omitempty" comment:"Defines an OpenTelemetry metric endpoint. Accepts OTLP/HTTP and/or OTLP/gRPC."`
	HostLog               []*HostLog               `toml:"host-log,omitempty" comment:"Defines a host log scraper."`
	Exporters             *Exporters               `toml:"exporters,omitempty" comment:"Optional configuration for exporting telemetry outside of adx-mon in parallel with sending to ADX.\nExporters are declared here and referenced by name in each collection source."`
	MetadataWatch         *MetadataWatch           `toml:"metadata-watch,omitempty" comment:"Optional configuration for watching dynamic metadata to add to logs and metrics."`
	AddMetadataLabels     *AddMetadataLabels       `toml:"add-metadata-labels,omitempty" comment:"Optional global configuration for adding dynamic metadata as labels to all logs and metrics."`
	Realtime              *Realtime                `toml:"realtime,omitempty" comment:"Optional configuration for realtime ingestion of selected tables.\nRealtime tables are rotated and transferred ahead of queued tables and the ingestor uploads them with streaming ingestion."`
}

type PrometheusScrape struct {
	Database                 string          `toml:"database" comment:"Database to store metrics in."`
	StaticScrapeTarget       []*ScrapeTarget `toml:"static-scrape-target" comment:"Defines a static scrape target."`
	ScrapeIntervalSeconds    int             `toml:"scrape-interval" comment:"Scrape interval in seconds."`
	ScrapeTimeout            int             `toml:"scrape-timeout" comment:"Scrape timeout in seconds.  Scrapes time out at their interval if it is shorter."`
	ScrapeConcurrency        int             `toml:"scrape-concurrency,omitempty" comment:"Maximum number of targets scraped at once.  Defaults to 4."`
	DisableMetricsForwarding bool            `toml:"disable-metrics-forwarding" comment:"Disable metrics forwarding to endpoints."`
	DisableDiscovery         bool            `toml:"disable-discovery" comment:"Disable discovery of kubernetes pod targets."`

	DefaultDropMetrics        *bool              `toml:"default-drop-metrics" comment:"Default to dropping all metrics.  Only metrics matching a keep rule will be kept."`
	AddLabels                 map[string]string  `toml:"add-labels" comment:"Key/value pairs of labels to add to all metrics."`
	DropLabels                map[string]string  `toml:"drop-labels" comment:"Labels to drop if they match a metrics regex in the format <metrics regex>=<label name>."`
	DropMetrics               []string           `toml:"drop-metrics" comment:"Regexes of metrics to drop."`
	KeepMetrics               []string           `toml:"keep-metrics" comment:"Regexes of metrics to keep."`
	KeepMetricsWithLabelValue []LabelMatcher     `toml:"keep-metrics-with-label-value" comment:"Regexes of metrics to keep if they have the given label and value."`
	AddMetadataLabels         *AddMetadataLabels `toml:"add-metadata-labels" comment:"Optional configuration for adding dynamic metadata as labels to metrics scraped from this source."`

	ScrapeTLSProfiles map[string]scrapetls.Profile `toml:"scrape-tls-profiles,omitempty" comment:"Named identities for scraping exporters with HTTP Basic authentication over verified TLS.  Targets select a profile by name."`

	Exporters []string `toml:"exporters" comment:"List of exporter names to forward metrics to."`
}

func (s *PrometheusScrape) Validate() error {
	if s.Database == "" {
		return errors.New("prom-scrape.database must be set")
	}

	for name, profile := range s.ScrapeTLSProfiles {
		if name == "" {
			return errors.New("prom-scrape.scrape-tls-profiles name must not be empty")
		}
		if err := profile.Validate(); err != nil {
			return fmt.Errorf("prom-scrape.scrape-tls-profiles.%s: %w", name, err)
		}
	}

	for i, v := range s.StaticScrapeTarget {
		if err := v.Validate(); err != nil {
			return fmt.Errorf("prom-scrape.static-scrape-target[%d].%w", i, err)
		}
		if err := v.validateTLSProfile(s.ScrapeTLSProfiles); err != nil {
			return fmt.Errorf("prom-scrape.static-scrape-target[%d].%w", i, err)
		}
	}

	if s.ScrapeIntervalSeconds <= 0 {
		return errors.New("prom-scrape.scrape-interval must be greater than 0")
	}

	if s.ScrapeConcurrency < 0 {
		return errors.New("prom-scrape.scrape-concurrency must not be negative")
	}
	return nil
}

type KubeletDiscovery struct {
	Host           string `toml:"host,omitempty" comment:"Kubelet host address. Defaults to node name from NODE_NAME env var, or '127.0.0.1' if not set"`
	Port           int    `toml:"port,omitempty" comment:"Kubelet port. Defaults to 10250"`
	PollInterval   int    `toml:"poll-interval,omitempty" comment:"How often to poll the kubelet for pod updates (seconds). Defaults to 10"`
	RequestTimeout int    `toml:"request-timeout,omitempty" comment:"Request timeout for kubelet API calls (seconds). Defaults to 9"`
	TokenPath      string `toml:"token-path,omitempty" comment:"Path to service account token. Defaults to /var/run/secrets/kubernetes.io/serviceaccount/token"`
	CAPath         string `toml:"ca-path,omitempty" comment:"Path to CA certificate for TLS verification. Defaults to /var/run/secrets/kubernetes.io/serviceaccount/ca.crt"`
}

func (k *KubeletDiscovery) Validate() error {
	if k.Port < 0 || k.Port > 65535 {
		return errors.New("kubelet-discovery.port must be between 0 and 65535")
	}

	if k.PollInterval != 0 && k.PollInterval < 1 {
		return errors.New("kubelet-discovery.poll-interval must be at least 1 second")
	}

	if k.RequestTimeout != 0 && k.RequestTimeout < 1 {
		return errors.New("kubelet-discovery.request-timeout must be at least 1 second")
	}

	return nil
}

type LabelMatcher struct {
	LabelRegex string `toml:"label-regex," comment:"The regex to match the label value against.  If the label value matches, the metric will be kept."`
	ValueRegex string `toml:"value-regex" comment:"The regex to match the label value against.  If the label value matches, the metric will be kept."`
}

type ScrapeTarget struct {
	ScrapeInterval *string `toml:"scrape-interval,omitempty" comment:"Optional positive Go duration (e.g. 60s or 500ms). Omit to inherit the global scrape interval."`
	HostRegex      string  `toml:"host-regex" comment:"The regex to match the host name against.  If the hostname matches, the URL will be scraped."`
	URL            string  `toml:"url" comment:"The URL to scrape."`
	Namespace      string  `toml:"namespace" comment:"The namespace label to add for metrics scraped at this URL."`
	Pod            string  `toml:"pod" comment:"The pod label to add for metrics scraped at this URL."`
	Container      string  `toml:"container" comment:"The container label to add for metrics scraped at this URL."`
	TLSProfile     string  `toml:"tls-profile,omitempty" comment:"Optional name of a scrape TLS profile used to scrape this URL.  Requires an https URL."`
}

type LiftLabel struct {
	Name       string `toml:"name" comment:"The name of the label to lift."`
	ColumnName string `toml:"column" comment:"The name of the column to lift the label to."`
}

type LiftResource struct {
	Name       string `toml:"name" comment:"The name of the resource to lift."`
	ColumnName string `toml:"column" comment:"The name of the column to lift the resource to."`
}

func (t *ScrapeTarget) Validate() error {
	if t.HostRegex == "" {
		return errors.New("host-regex must be set")
	}
	if t.URL == "" {
		return errors.New("url must be set")
	}
	if t.Namespace == "" {
		return errors.New("namespace must be set")
	}
	if t.Pod == "" {
		return errors.New("pod must be set")
	}
	if t.Container == "" {
		return errors.New("container must be set")
	}
	_, err := t.ParseScrapeInterval()
	return err
}

func (t *ScrapeTarget) validateTLSProfile(profiles map[string]scrapetls.Profile) error {
	if t.TLSProfile == "" {
		return nil
	}
	if _, ok := profiles[t.TLSProfile]; !ok {
		return fmt.Errorf("tls-profile %q is not defined in prom-scrape.scrape-tls-profiles", t.TLSProfile)
	}
	if err := scrapetls.ValidateTarget(t.URL); err != nil {
		return fmt.Errorf("url: %w", err)
	}
	return nil
}

// ParseScrapeInterval returns zero when omitted so the scheduler uses the global interval.
func (t *ScrapeTarget) ParseScrapeInterval() (time.Duration, error) {
	if t.ScrapeInterval == nil {
		return 0, nil
	}
	interval, err := time.ParseDuration(*t.ScrapeInterval)
	if err != nil {
		return 0, fmt.Errorf("scrape-interval %q must be a positive Go duration: %w", *t.ScrapeInterval, err)
	}
	if interval <= 0 {
		return 0, fmt.Errorf("scrape-interval %q must be greater than 0", *t.ScrapeInterval)
	}
	return interval, nil
}

type PrometheusRemoteWrite struct {
	Database                 string `toml:"database" comment:"Database to store metrics in."`
	Path                     string `toml:"path" comment:"The path to listen on for prometheus remote write requests.  Defaults to /receive."`
	RequestTimeoutSeconds    int    `toml:"request-timeout-seconds,omitempty" comment:"Maximum duration in seconds for a remote write request. Defaults to 15 and cannot exceed 300."`
	DisableMetricsForwarding *bool  `toml:"disable-metrics-forwarding" comment:"Disable metrics forwarding to endpoints."`

	DefaultDropMetrics        *bool              `toml:"default-drop-metrics" comment:"Default to dropping all metrics.  Only metrics matching a keep rule will be kept."`
	AddLabels                 map[string]string  `toml:"add-labels" comment:"Key/value pairs of labels to add to all metrics."`
	DropLabels                map[string]string  `toml:"drop-labels" comment:"Labels to drop if they match a metrics regex in the format <metrics regex>=<label name>."`
	DropMetrics               []string           `toml:"drop-metrics" comment:"Regexes of metrics to drop."`
	KeepMetrics               []string           `toml:"keep-metrics" comment:"Regexes of metrics to keep."`
	KeepMetricsWithLabelValue []LabelMatcher     `toml:"keep-metrics-with-label-value" comment:"Regexes of metrics to keep if they have the given label and value."`
	AddMetadataLabels         *AddMetadataLabels `toml:"add-metadata-labels" comment:"Optional configuration for adding dynamic metadata as labels to metrics received on this endpoint."`

	Exporters []string `toml:"exporters" comment:"List of exporter names to forward metrics to."`
}

func (w *PrometheusRemoteWrite) Validate() error {
	if _, err := w.RequestTimeout(); err != nil {
		return err
	}
	if w.Path == "" {
		return errors.New("prometheus-remote-write.path must be set")
	}

	if w.Database == "" {
		return errors.New("prometheus-remote-write.database must be set")
	}

	for k, v := range w.AddLabels {
		if k == "" {
			return errors.New("prometheus-remote-write.add-labels key must be set")
		}
		if v == "" {
			return errors.New("prometheus-remote-write.add-labels value must be set")
		}
	}

	for k, v := range w.DropLabels {
		if k == "" {
			return errors.New("prometheus-remote-write.drop-labels key must be set")
		}
		if v == "" {
			return errors.New("prometheus-remote-write.drop-labels value must be set")
		}
	}

	for _, v := range w.KeepMetricsWithLabelValue {
		if v.LabelRegex == "" {
			return errors.New("prometheus-remote-write.keep-metrics-with-label-value key must be set")
		}

		if v.ValueRegex == "" {
			return errors.New("prometheus-remote-write.keep-metrics-with-label-value value must be set")
		}
	}

	return nil
}

func (w *PrometheusRemoteWrite) RequestTimeout() (time.Duration, error) {
	return defaultRequestTimeout(w.RequestTimeoutSeconds, "prometheus-remote-write")
}

type OtelLog struct {
	RequestTimeoutSeconds int                `toml:"request-timeout-seconds,omitempty" comment:"Maximum duration in seconds for an OTLP/HTTP logs request. Defaults to 15 and cannot exceed 300."`
	AddAttributes         map[string]string  `toml:"add-attributes" comment:"Key/value pairs of attributes to add to all logs."`
	AddMetadataLabels     *AddMetadataLabels `toml:"add-metadata-labels" comment:"Optional configuration for adding dynamic metadata as labels to logs received on this endpoint."`
	LiftAttributes        []string           `toml:"lift-attributes" comment:"Attributes lifted from the Body and added to Attributes."`
	Transforms            []*LogTransform    `toml:"transforms" comment:"Defines a list of transforms to apply to log lines."`
	Exporters             []string           `toml:"exporters" comment:"List of exporter names to forward logs to."`
}

func (w *OtelLog) Validate() error {
	if _, err := w.RequestTimeout(); err != nil {
		return err
	}
	for k, v := range w.AddAttributes {
		if k == "" {
			return errors.New("otel-log.add-attributes key must be set")
		}
		if v == "" {
			return errors.New("otel-log.add-attributes value must be set")
		}
	}

	for _, v := range w.Transforms {
		if v == nil {
			return errors.New("otel-log.transforms entry must not be nil")
		}
		if !transforms.IsValidTransformType(v.Name) {
			return fmt.Errorf("otel-log.transforms %s is not a valid transform", v.Name)
		}
	}

	return nil
}

func (w *OtelLog) RequestTimeout() (time.Duration, error) {
	return defaultRequestTimeout(w.RequestTimeoutSeconds, "otel-log")
}

type OtelMetric struct {
	Database                 string `toml:"database" comment:"Database to store metrics in."`
	Path                     string `toml:"path" comment:"The path to listen on for OTLP/HTTP requests."`
	GrpcPort                 int    `toml:"grpc-port" comment:"The port to listen on for OTLP/gRPC requests."`
	RequestTimeoutSeconds    int    `toml:"request-timeout-seconds,omitempty" comment:"Maximum duration in seconds for an OTLP metrics request. Defaults to 15 and cannot exceed 300."`
	DisableMetricsForwarding *bool  `toml:"disable-metrics-forwarding" comment:"Disable metrics forwarding to endpoints."`

	DefaultDropMetrics        *bool              `toml:"default-drop-metrics" comment:"Default to dropping all metrics.  Only metrics matching a keep rule will be kept."`
	AddLabels                 map[string]string  `toml:"add-labels" comment:"Key/value pairs of labels to add to all metrics."`
	DropLabels                map[string]string  `toml:"drop-labels" comment:"Labels to drop if they match a metrics regex in the format <metrics regex>=<label name>.  These are dropped from all metrics collected by this agent"`
	DropMetrics               []string           `toml:"drop-metrics" comment:"Regexes of metrics to drop."`
	KeepMetrics               []string           `toml:"keep-metrics" comment:"Regexes of metrics to keep."`
	KeepMetricsWithLabelValue []LabelMatcher     `toml:"keep-metrics-with-label-value" comment:"Regexes of metrics to keep if they have the given label and value."`
	AddMetadataLabels         *AddMetadataLabels `toml:"add-metadata-labels" comment:"Optional configuration for adding dynamic metadata as labels to metrics received on this endpoint."`

	Exporters []string `toml:"exporters" comment:"List of exporter names to forward metrics to."`
}

func (w *OtelMetric) Validate() error {
	if _, err := w.RequestTimeout(); err != nil {
		return err
	}
	if w.Database == "" {
		return errors.New("otel-metric.database must be set")
	}

	if w.Path == "" && w.GrpcPort == 0 {
		return errors.New("otel-metric.path or otel-metric.grpc-port must be set")
	}

	if w.GrpcPort != 0 {
		if w.GrpcPort < 1 || w.GrpcPort > 65535 {
			return errors.New("otel-metric.grpc-port must be between 1 and 65535")
		}
	}

	for k, v := range w.AddLabels {
		if k == "" {
			return errors.New("otel-metric.add-labels key must be set")
		}
		if v == "" {
			return errors.New("otel-metric.add-labels value must be set")
		}
	}

	for k, v := range w.DropLabels {
		if k == "" {
			return errors.New("otel-metric.drop-labels key must be set")
		}
		if v == "" {
			return errors.New("otel-metric.drop-labels value must be set")
		}
	}

	for _, v := range w.KeepMetricsWithLabelValue {
		if v.LabelRegex == "" {
			return errors.New("otel-metric.keep-metrics-with-label-value label-regex must be set")
		}

		if v.ValueRegex == "" {
			return errors.New("otel-metric.keep-metrics-with-label-value value-regex must be set")
		}
	}

	return nil
}

func (w *OtelMetric) RequestTimeout() (time.Duration, error) {
	return defaultRequestTimeout(w.RequestTimeoutSeconds, "otel-metric")
}

func defaultRequestTimeout(timeoutSeconds int, endpoint string) (time.Duration, error) {
	if timeoutSeconds < 0 {
		return 0, fmt.Errorf("%s.request-timeout-seconds must be greater than 0", endpoint)
	}
	if timeoutSeconds > MaxRequestTimeoutSeconds {
		return 0, fmt.Errorf("%s.request-timeout-seconds must not exceed %d", endpoint, MaxRequestTimeoutSeconds)
	}
	if timeoutSeconds == 0 {
		timeoutSeconds = DefaultRequestTimeoutSeconds
	}
	return time.Duration(timeoutSeconds) * time.Second, nil
}

type HostLog struct {
	DisableKubeDiscovery bool               `toml:"disable-kube-discovery" comment:"Disable discovery of Kubernetes pod targets. Only one HostLog configuration can use Kubernetes discovery."`
	AddAttributes        map[string]string  `toml:"add-attributes" comment:"Key/value pairs of attributes to add to all logs."`
	AddMetadataLabels    *AddMetadataLabels `toml:"add-metadata-labels" comment:"Optional configuration for adding dynamic metadata as labels to logs collected from this source."`
	StaticFileTargets    []*TailTarget      `toml:"file-target" comment:"Defines a tail file target."`
	StaticPodTargets     []*PodTarget       `toml:"static-pod-target" comment:"Defines a static Kubernetes pod target to scrape. These are pods managed by the Kubelet and not discoverable via the apiserver."`
	JournalTargets       []*JournalTarget   `toml:"journal-target" comment:"Defines a journal target to scrape."`
	KernelTargets        []*KernelTarget    `toml:"kernel-target" comment:"Defines a kernel target to scrape."`
	Transforms           []*LogTransform    `toml:"transforms" comment:"Defines a list of transforms to apply to log lines."`
	Exporters            []string           `toml:"exporters" comment:"List of exporter names to forward logs to."`
}

func (w *HostLog) Validate() error {
	for k, v := range w.AddAttributes {
		if k == "" {
			return errors.New("host-log.add-attributes key must be set")
		}
		if v == "" {
			return errors.New("host-log.add-attributes value must be set")
		}
	}

	// Empty is ok - defaults to plain
	validLogTypes := []sourceparse.Type{sourceparse.LogTypeDocker, sourceparse.LogTypeCri, sourceparse.LogTypeKubernetes, sourceparse.LogTypePlain, ""}

	for _, v := range w.StaticFileTargets {
		if v.FilePath == "" {
			return errors.New("host-log.file-target.file-path must be set")
		}
		if v.Database == "" {
			return errors.New("host-log.file-target.database must be set")
		}
		if v.Table == "" {
			return errors.New("host-log.file-target.table must be set")
		}

		foundValidType := slices.Contains(validLogTypes, v.LogType)
		if !foundValidType {
			return fmt.Errorf("host-log.file-target.log-type %s is not a valid log type", v.LogType)
		}

		for _, parserName := range v.Parsers {
			if !parser.IsValidParser(parserName) {
				return fmt.Errorf("host-log.file-target.parsers %s is not a valid parser", parserName)
			}
		}
	}

	for _, v := range w.JournalTargets {
		if err := v.Validate(); err != nil {
			return fmt.Errorf("host-log.journal-target.%w", err)
		}
	}

	for _, v := range w.KernelTargets {
		if err := v.Validate(); err != nil {
			return fmt.Errorf("host-log.kernel-target.%w", err)
		}
	}

	for _, v := range w.Transforms {
		if v == nil {
			return errors.New("host-log.transforms entry must not be nil")
		}
		if !transforms.IsValidTransformType(v.Name) {
			return fmt.Errorf("host-log.transforms %s is not a valid transform", v.Name)
		}
	}

	return nil
}

type JournalTarget struct {
	Matches       []string `toml:"matches" comment:"Matches for the journal reader based on journalctl MATCHES. To select a systemd unit, use the field _SYSTEMD_UNIT. (e.g. '_SYSTEMD_UNIT=avahi-daemon.service' for selecting logs from the avahi-daemon service.)"`
	Database      string   `toml:"database" comment:"Database to store logs in."`
	Table         string   `toml:"table" comment:"Table to store logs in."`
	Parsers       []string `toml:"parsers" comment:"Parsers to apply sequentially to the log line."`
	JournalFields []string `toml:"journal-fields" comment:"Optional journal metadata fields http://www.freedesktop.org/software/systemd/man/systemd.journal-fields.html"`
	JournalPath   string   `toml:"journal-path" comment:"Optional directory to read journal files from. When unset, the local system journal is opened, which only exposes the journal matching the current machine ID. Set this to read a journal belonging to another machine ID, such as a host journal bind-mounted into a container."`
}

func (j *JournalTarget) Validate() error {
	if j.Database == "" {
		return errors.New("database must be set")
	}
	if j.Table == "" {
		return errors.New("table must be set")
	}

	haveFirstFilter := false
	for _, filter := range j.Matches {
		if filter == "" {
			return errors.New("match must have a value")
		}

		if filter == "+" {
			if !haveFirstFilter {
				return errors.New("matches must not start with +")
			}
			continue
		}

		splitVals := strings.Split(filter, "=")
		if len(splitVals) != 2 {
			return fmt.Errorf("match %s must be in the format key=value", filter)
		}
		if splitVals[0] == "" {
			return fmt.Errorf("match %s must have a key", filter)
		}
		if splitVals[1] == "" {
			return fmt.Errorf("match %s must have a value", filter)
		}
		haveFirstFilter = true
	}

	for _, parserName := range j.Parsers {
		if !parser.IsValidParser(parserName) {
			return fmt.Errorf("parsers %s is not a valid parser", parserName)
		}
	}

	return nil
}

type TailTarget struct {
	FilePath      string            `toml:"file-path" comment:"The path to the file to tail."`
	LogType       sourceparse.Type  `toml:"log-type" comment:"The type of log being output. This defines how timestamps and log messages are extracted from structured log types like docker json files. Options are: docker, cri, kubernetes, plain, or unset."`
	Database      string            `toml:"database" comment:"Database to store logs in."`
	Table         string            `toml:"table" comment:"Table to store logs in."`
	Parsers       []string          `toml:"parsers" comment:"Parsers to apply sequentially to the log line."`
	AddAttributes map[string]string `toml:"add-attributes,omitempty" comment:"String resource attributes added to each log from this file."`
}

type KernelTarget struct {
	Database string `toml:"database" comment:"Database to store logs in."`
	Table    string `toml:"table" comment:"Table to store logs in."`
	Priority string `toml:"priority" comment:"One of emerg, alert, crit, err, warning, notice, info, debug, default is info."`
}

func (k *KernelTarget) Validate() error {
	if k.Database == "" {
		return errors.New("database must be set")
	}
	if k.Table == "" {
		return errors.New("table must be set")
	}
	if k.Priority == "" {
		k.Priority = "info"
	}
	// Create a map of valid priorities from the kmsg package
	validPriorities := make(map[string]bool)
	for i := kmsg.Emerg; i <= kmsg.Debug; i++ {
		validPriorities[i.String()] = true
	}

	if !validPriorities[k.Priority] {
		return fmt.Errorf("priority %q is not valid, must be one of: emerg, alert, crit, err, warning, notice, info, debug",
			k.Priority)
	}
	return nil
}

type PodTarget struct {
	Namespace    string            `toml:"namespace" comment:"The namespace of the pod to scrape."`
	Name         string            `toml:"name" comment:"The name of the pod to scrape."`
	LabelTargets map[string]string `toml:"label-targets" comment:"The labels to match on the pod.  If the pod has all of these labels, it will be scraped."`
	Destination  string            `toml:"destination" comment:"The destination to send the logs to.  Syntax matches that of adx-mon/log-destination annotations."`
	Parsers      []string          `toml:"parsers" comment:"Parsers to apply sequentially to the log line."`
}

type LogTransform struct {
	Name   string         `toml:"name" comment:"The name of the transform to apply to the log line."`
	Config map[string]any `toml:"config" comment:"The configuration for the transform."`
}

func (c *Config) Validate() error {
	if c.TransferMaxIdleConnsPerHost < 0 {
		return errors.New("transfer-max-idle-conns-per-host must not be negative")
	}
	if c.TransferIdleConnTimeoutSeconds < 0 {
		return errors.New("transfer-idle-conn-timeout-seconds must not be negative")
	}
	maxIdleConnTimeoutSeconds := int64(math.MaxInt64) / int64(time.Second)
	if c.TransferIdleConnTimeoutSeconds > maxIdleConnTimeoutSeconds {
		return fmt.Errorf("transfer-idle-conn-timeout-seconds must not exceed %d", maxIdleConnTimeoutSeconds)
	}

	disk := c.MaxDiskUsage
	if disk <= 0 {
		disk = 10 * 1024 * 1024 * 1024
	}
	segments := c.MaxSegmentCount
	if segments <= 0 {
		segments = 10000
	}
	if _, err := wal.ResolveAdmission(wal.Usage{Bytes: disk, Segments: segments}, c.MaxTableDiskUsage, c.MaxTableSegmentCount, c.DisableTableLimits, c.TableLimits); err != nil {
		return err
	}
	backend := c.StorageBackend
	if backend == "" {
		backend = DefaultConfig.StorageBackend
	}

	if _, err := storage.ParseBackend(backend); err != nil {
		return err
	}

	if c.StorageBackend == "" {
		c.StorageBackend = backend
	}

	if c.KubeletDiscovery != nil {
		if err := c.KubeletDiscovery.Validate(); err != nil {
			return err
		}
	}

	if c.Exporters != nil {
		if err := c.Exporters.Validate(); err != nil {
			return err
		}
	}

	if c.MetadataWatch != nil {
		if err := c.MetadataWatch.Validate(); err != nil {
			return err
		}
	}

	if c.AddMetadataLabels != nil {
		if err := c.AddMetadataLabels.Validate(c); err != nil {
			return err
		}
	}

	tlsCertEmpty := c.TLSCertFile == ""
	tlsKeyEmpty := c.TLSKeyFile == ""
	if tlsCertEmpty != tlsKeyEmpty {
		return errors.New("tls-cert-file and tls-key-file must both be set or both be empty")
	}

	for _, v := range c.LiftLabels {
		if v.Name == "" {
			return errors.New("lift-labels.name must be set")
		}
		if v.ColumnName != "" {
			if !validColumnName.MatchString(v.ColumnName) {
				return fmt.Errorf("lift-labels.column-name `%s` contains invalid characters", v.ColumnName)
			}
		}
	}

	for _, v := range c.LiftResources {
		if v.Name == "" {
			return errors.New("lift-resources.name must be set")
		}
		if v.ColumnName != "" {
			if !validColumnName.MatchString(v.ColumnName) {
				return fmt.Errorf("lift-resources.column-name `%s` contains invalid characters", v.ColumnName)
			}
		}
	}

	existingPaths := make(map[string]struct{})
	for _, v := range c.PrometheusRemoteWrite {
		if err := v.Validate(); err != nil {
			return err
		}

		if v.AddMetadataLabels != nil {
			if err := v.AddMetadataLabels.Validate(c); err != nil {
				return fmt.Errorf("prometheus-remote-write[%s].add-metadata-labels: %w", v.Path, err)
			}
		}

		if _, ok := existingPaths[v.Path]; ok {
			return fmt.Errorf("prometheus-remote-write.path %s is already defined", v.Path)
		}
		existingPaths[v.Path] = struct{}{}

		for _, exporterName := range v.Exporters {
			if !HasMetricsExporter(exporterName, c.Exporters) {
				return fmt.Errorf("prometheus-remote-write.exporters %q not found", exporterName)
			}
		}
	}

	if c.OtelLog != nil {
		if err := c.OtelLog.Validate(); err != nil {
			return err
		}

		if c.OtelLog.AddMetadataLabels != nil {
			if err := c.OtelLog.AddMetadataLabels.Validate(c); err != nil {
				return fmt.Errorf("otel-log.add-metadata-labels: %w", err)
			}
		}

		for _, exporterName := range c.OtelLog.Exporters {
			if !HasLogsExporter(exporterName, c.Exporters) {
				return fmt.Errorf("otel-log.exporters %q not found", exporterName)
			}
		}
	}

	tailScrapingFromKube := false
	for i, v := range c.HostLog {
		if err := v.Validate(); err != nil {
			return err
		}

		if v.AddMetadataLabels != nil {
			if err := v.AddMetadataLabels.Validate(c); err != nil {
				return fmt.Errorf("host-log[%d].add-metadata-labels: %w", i, err)
			}
		}
		if !v.DisableKubeDiscovery {
			if tailScrapingFromKube {
				return fmt.Errorf("host-log[%d].disable-kube-discovery not set for more than one HostLog configuration", i)
			}
			tailScrapingFromKube = true
		}

		for _, exporterName := range v.Exporters {
			if !HasLogsExporter(exporterName, c.Exporters) {
				return fmt.Errorf("host-log[%d].exporters %q not found", i, exporterName)
			}
		}
	}

	for i, v := range c.OtelMetric {
		if err := v.Validate(); err != nil {
			return err
		}

		if v.AddMetadataLabels != nil {
			if err := v.AddMetadataLabels.Validate(c); err != nil {
				return fmt.Errorf("otel-metric[%d].add-metadata-labels: %w", i, err)
			}
		}

		if v.Path != "" {
			if _, ok := existingPaths[v.Path]; ok {
				return fmt.Errorf("otel-metric[%d].path %s is already defined", i, v.Path)
			}
			existingPaths[v.Path] = struct{}{}
		}

		for _, exporterName := range v.Exporters {
			if !HasMetricsExporter(exporterName, c.Exporters) {
				return fmt.Errorf("otel-metric[%d].exporters %q not found", i, exporterName)
			}
		}
	}

	if c.PrometheusScrape != nil {
		if err := c.PrometheusScrape.Validate(); err != nil {
			return err
		}

		if c.PrometheusScrape.AddMetadataLabels != nil {
			if err := c.PrometheusScrape.AddMetadataLabels.Validate(c); err != nil {
				return fmt.Errorf("prometheus-scrape.add-metadata-labels: %w", err)
			}
		}

		for _, exporterName := range c.PrometheusScrape.Exporters {
			if !HasMetricsExporter(exporterName, c.Exporters) {
				return fmt.Errorf("prometheus-scrape.exporters %q not found", exporterName)
			}
		}
	}

	if c.WALFlushIntervalMilliSeconds == 0 {
		c.WALFlushIntervalMilliSeconds = DefaultConfig.WALFlushIntervalMilliSeconds
	} else if c.WALFlushIntervalMilliSeconds < 0 {
		return errors.New("wal-flush-interval must be greater than 0")
	}

	if c.Realtime != nil {
		if c.StorageBackend != string(storage.BackendADX) {
			return fmt.Errorf("realtime is only supported with storage-backend %q", storage.BackendADX)
		}

		maxDiskUsage := c.MaxDiskUsage
		if maxDiskUsage <= 0 {
			maxDiskUsage = DefaultMaxDiskUsage
		}
		if err := c.Realtime.Validate(maxDiskUsage); err != nil {
			return err
		}
	}

	return nil
}

func (c *Config) processStringFields(v reflect.Value, f func(string) string) {
	switch v.Kind() {
	case reflect.String:
		v.SetString(f(v.String()))
	case reflect.Struct:
		for _, field := range v.Fields() {
			c.processStringFields(field, f)
		}
	case reflect.Pointer:
		if v.IsNil() {
			return
		}
		v = v.Elem()
		c.processStringFields(v, f)
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			c.processStringFields(v.Index(i), f)
		}
	case reflect.Map:
		for _, key := range v.MapKeys() {
			value := v.MapIndex(key)
			if value.Kind() == reflect.String {
				v.SetMapIndex(key, reflect.ValueOf(f(value.String())))
				continue
			}

			// Map values are not addressable, so update a copy and store it back.
			elem := reflect.New(value.Type()).Elem()
			elem.Set(value)
			c.processStringFields(elem, f)
			v.SetMapIndex(key, elem)
		}
	}
}

// ReplaceVariable replaces all instances of the given variable with the given value.
func (c *Config) ReplaceVariable(variable, value string) {
	c.processStringFields(reflect.ValueOf(c), func(s string) string {
		return strings.ReplaceAll(s, variable, value)
	})
}
