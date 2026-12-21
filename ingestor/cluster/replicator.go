package cluster

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Azure/adx-mon/metrics"
	"github.com/Azure/adx-mon/pkg/logger"
	"github.com/Azure/adx-mon/pkg/service"
	"github.com/Azure/adx-mon/pkg/wal"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/multierr"
)

// transferConnsPerPeer is how many connections the replicator opens to each peer, and so how many transfers to a peer
// run at once.
const transferConnsPerPeer = 5

// maxSchedulerRetry bounds how long the scheduler defers a destination on
// behalf of one peer. The per-peer backoff remains authoritative.
const maxSchedulerRetry = time.Second

type ReplicatorOpts struct {
	// Partitioner is used to determine which node owns a given metric.
	Partitioner MetricPartitioner

	// Health is used to report the health of the peer replication.
	Health PeerHealthReporter

	// SegmentRemover is used to remove segments after they have been replicated.
	SegmentRemover SegmentRemover

	// InsecureSkipVerify controls whether a client verifies the server's certificate chain and host name.
	InsecureSkipVerify bool

	// Hostname is the name of the current node.
	Hostname string

	// MaxTransferConcurrency is the maximum number of concurrent transfer requests to in flight at a time.
	// Default is 5.
	MaxTransferConcurrency int

	// DisableGzip controls whether the client uses gzip compression for transfer requests.
	DisableGzip bool

	// QueuedReservedWorkersPercent is the percentage of transfer workers reserved for queued batches.  Defaults to
	// DefaultQueuedReservedWorkersPercent.
	QueuedReservedWorkersPercent int

	// PeerTransfer marks ingestor-to-ingestor requests and enables size-based transfer deadlines.
	PeerTransfer bool

	// TransferLatency, if set, records the age of the oldest segment in each transferred batch by database.
	TransferLatency *prometheus.HistogramVec

	// TransferOutcomes, if set, counts transfers by outcome (see transferOutcome), and TransferSegments, if set,
	// records the number of segments in each transfer.
	TransferOutcomes *prometheus.CounterVec
	TransferSegments prometheus.Observer

	// MaxTransfersPerTable, when positive, is how many transfers of one table run at once.  Batches of a table wait
	// behind its running transfer and are merged, so the owner receives fewer, larger transfers for the table.  When
	// zero, a table may use every worker except the reserved ones.
	MaxTransfersPerTable int

	// MaxBatchSegments and MaxTransferSize bound a batch made by merging the batches waiting for a table.
	// MaxBatchSegments defaults to DefaultMaxSegmentCount; a negative value disables merging.
	MaxBatchSegments int
	MaxTransferSize  int64

	// TransferMaxIdleConnsPerHost controls the maximum number of idle connections per host used by the transfer client.
	// Zero uses the existing default of transferConnsPerPeer. The total connection cap per host remains
	// transferConnsPerPeer, so higher values do not retain additional connections.
	TransferMaxIdleConnsPerHost int

	// TransferIdleConnTimeout controls how long an idle connection used by the transfer client is kept alive.
	// Zero uses the existing default of 90 seconds.
	TransferIdleConnTimeout time.Duration
}

type SegmentRemover interface {
	Remove(path string) error
}

// Replicator manages the transfer of local segments to other nodes.
type Replicator interface {
	service.Component
	// TransferQueue returns a channel that can be used to transfer files to other nodes.
	TransferQueue() chan *Batch

	// RealtimeTransferQueue returns a channel for realtime batches.  They are transferred before queued batches.
	RealtimeTransferQueue() chan *Batch
}

type replicator struct {
	queue         chan *Batch
	realtimeQueue chan *Batch
	cli           *Client
	wg            sync.WaitGroup
	closeFn       context.CancelFunc

	hostname string

	// Partitioner is used to determine which node owns a given metric.
	Partitioner         MetricPartitioner
	Health              PeerHealthReporter
	SegmentRemover      SegmentRemover
	transferConcurrency int
	reservedPercent     int
	perTable            int
	mergeSegments       int
	mergeBytes          int64
	backoff             destinationBackoff
	transferLatency     *prometheus.HistogramVec
	transferOutcomes    *prometheus.CounterVec
	transferSegments    prometheus.Observer
}

func NewReplicator(opts ReplicatorOpts) (Replicator, error) {
	transferConcurrency := 5
	if opts.MaxTransferConcurrency > 0 {
		transferConcurrency = opts.MaxTransferConcurrency
	}
	maxIdleConnsPerHost := transferConnsPerPeer
	if opts.TransferMaxIdleConnsPerHost > 0 {
		maxIdleConnsPerHost = opts.TransferMaxIdleConnsPerHost
	}
	idleConnTimeout := 90 * time.Second
	if opts.TransferIdleConnTimeout > 0 {
		idleConnTimeout = opts.TransferIdleConnTimeout
	}

	// Keep every connection to a peer idle when it is not in use so bursts reuse them instead of reconnecting.
	cli, err := NewClient(ClientOpts{
		Timeout:               30 * time.Second,
		InsecureSkipVerify:    opts.InsecureSkipVerify,
		Close:                 false,
		MaxIdleConnsPerHost:   maxIdleConnsPerHost,
		MaxConnsPerHost:       transferConnsPerPeer,
		MaxIdleConns:          transferConcurrency,
		IdleConnTimeout:       idleConnTimeout,
		ResponseHeaderTimeout: transferResponseHeaderTimeout,
		DisableHTTP2:          true,
		DisableKeepAlives:     false,
		DisableGzip:           opts.DisableGzip,
		PeerTransfer:          opts.PeerTransfer,
	})
	if err != nil {
		return nil, err
	}

	mergeSegments := DefaultMaxSegmentCount
	if opts.MaxBatchSegments != 0 {
		mergeSegments = max(0, opts.MaxBatchSegments)
	}

	return &replicator{
		perTable:            opts.MaxTransfersPerTable,
		mergeSegments:       mergeSegments,
		mergeBytes:          opts.MaxTransferSize,
		queue:               make(chan *Batch, 10000),
		realtimeQueue:       make(chan *Batch, 10000),
		cli:                 cli,
		hostname:            opts.Hostname,
		Partitioner:         opts.Partitioner,
		Health:              opts.Health,
		SegmentRemover:      opts.SegmentRemover,
		transferConcurrency: transferConcurrency,
		reservedPercent:     opts.QueuedReservedWorkersPercent,
		transferLatency:     opts.TransferLatency,
		transferOutcomes:    opts.TransferOutcomes,
		transferSegments:    opts.TransferSegments,
	}, nil
}

func (r *replicator) Open(ctx context.Context) error {
	ctx, r.closeFn = context.WithCancel(ctx)
	r.wg.Add(r.transferConcurrency)
	// Queued transfers are scheduled fairly across destinations so one table
	// cannot monopolise the pool. Realtime transfers keep their direct path.
	queued := FairQueue(ctx, r.queue, FairQueueOpts{
		Workers:            r.transferConcurrency,
		Pipeline:           "transfer",
		MaxRunningPerTable: r.perTable,
		MergeSegments:      r.mergeSegments,
		MergeBytes:         r.mergeBytes,
		// Only as many transfers to a peer run as there are connections to it.  The rest wait in the queue, where
		// they keep merging, rather than holding a worker that waits for a connection.
		Group:              r.owner,
		MaxRunningPerGroup: transferConnsPerPeer,
	})
	queues := PriorityQueues{Realtime: r.realtimeQueue, Queued: queued}
	RunWorkers(ctx, queues, r.transferConcurrency, r.reservedPercent, func(batch *Batch) {
		r.transfer(ctx, batch)
	}, r.wg.Done)
	return nil
}

// owner returns the peer that owns batch's table.
func (r *replicator) owner(batch *Batch) string {
	owner, _ := r.Partitioner.Owner([]byte(batch.Prefix))
	return owner
}

func (r *replicator) Close() error {
	r.closeFn()
	r.wg.Wait()
	// Release the idle keep-alive connections the transfer client holds to
	// peers; without this they survive until the transport's IdleConnTimeout.
	return r.cli.Close()
}

func (r *replicator) TransferQueue() chan *Batch {
	return r.queue
}

func (r *replicator) RealtimeTransferQueue() chan *Batch {
	return r.realtimeQueue
}

func (r *replicator) transfer(ctx context.Context, batch *Batch) {
	if err := r.send(ctx, batch, batch.Segments, 0); err != nil {
		logger.Errorf("Failed to transfer batch to peer: %v", err)
	}

	batch.Release()
}

// TransferOutcomeNames are the outcomes transferOutcome reports.
var TransferOutcomeNames = []string{"accepted", "table_overloaded", "too_large", "bad_request", "exists", "locked", "peer_overloaded", "error"}

// transferOutcome names the outcome of a transfer for ReplicatorOpts.TransferOutcomes.
func transferOutcome(err error) string {
	var quota *wal.TableOverloadedError
	var oversized *wal.SegmentTooLargeError
	switch {
	case err == nil:
		return "accepted"
	case errors.As(err, &quota):
		return "table_overloaded"
	case errors.As(err, &oversized):
		return "too_large"
	case errors.Is(err, &ErrBadRequest{}):
		return "bad_request"
	case errors.Is(err, ErrSegmentExists):
		return "exists"
	case errors.Is(err, ErrSegmentLocked):
		return "locked"
	case errors.Is(err, ErrPeerOverloaded):
		return "peer_overloaded"
	default:
		return "error"
	}
}

// lockedRetryDelay returns how long a batch the owner reported as locked waits before it is retried: 100–300 ms, with
// jitter so batches locked at the same moment are not retried together.
func lockedRetryDelay() time.Duration {
	return 100*time.Millisecond + rand.N(200*time.Millisecond)
}

// maxSplitDepth bounds how many times an oversized batch is halved before it is
// reported as undeliverable.
const maxSplitDepth = 8

func (r *replicator) send(ctx context.Context, batch *Batch, segments []wal.SegmentInfo, depth int) error {
	if len(segments) == 0 {
		return nil
	}

	return func() error {
		paths := make([]string, len(segments))
		for i, seg := range segments {
			paths[i] = seg.Path
		}
		mr, err := wal.NewSegmentMerger(paths...)
		if err != nil && os.IsNotExist(err) {
			return nil
		} else if err != nil {
			return fmt.Errorf("open segments: %w", err)
		}
		defer mr.Close()

		// Merge batch of files into the first file at the destination.  This ensures we transfer
		// the full batch atomimcally.
		filename := filepath.Base(paths[0])

		db, table, schema, _, err := wal.ParseFilename(filename)
		if err != nil {
			return fmt.Errorf("parse segment filename: %w", err)
		}

		var key string
		if schema != "" {
			key = fmt.Sprintf("%s_%s_%s", db, table, schema)
		} else {
			key = fmt.Sprintf("%s_%s", db, table)
		}

		// Each metric is written to a distinct file.  The first part of the filename
		// is the metric name.  We use the metric name to determine which node owns
		// the metric.
		owner, addr := r.Partitioner.Owner([]byte(key))
		if !r.backoff.ready(owner, wal.Destination{Database: db, Table: table}, time.Now()) {
			return nil
		}

		// We're the owner of the file... leave it for the ingestor to upload.
		if owner == r.hostname {
			return nil
		}

		// If the peer is not healthy, don't attempt transferring the segment.  This could happen if we marked
		// the peer unhealthy after we received the batch to process.
		if !r.Health.IsPeerHealthy(owner) {
			return nil
		}

		start := time.Now()
		if r.cli.opts.PeerTransfer {
			var size int64
			for _, seg := range segments {
				size += seg.Size
			}
			transferCtx, cancelTransfer := withTransferDeadline(ctx, size)
			err = transferError(transferCtx, size, r.cli.Write(transferCtx, addr, filename, mr))
			cancelTransfer()
		} else {
			err = r.cli.Write(ctx, addr, filename, mr)
		}
		if r.transferOutcomes != nil {
			r.transferOutcomes.WithLabelValues(transferOutcome(err)).Inc()
		}
		if r.transferSegments != nil {
			r.transferSegments.Observe(float64(len(segments)))
		}
		if err != nil {
			if quota, ok := errors.AsType[*wal.TableOverloadedError](err); ok {
				// The authoritative backoff is per peer and destination. The
				// scheduler can only defer by destination, and a destination's
				// schema prefixes may be owned by different peers, so the
				// scheduler pause is kept short to avoid stalling work bound
				// for a healthy peer while still preventing a hot retry loop.
				r.backoff.deferUntil(owner, quota.Destination, time.Now().Add(quota.RetryAfter))
				batch.RetryAfter(min(quota.RetryAfter, maxSchedulerRetry))
				return nil
			}
			if oversized, ok := errors.AsType[*wal.SegmentTooLargeError](err); ok {
				return r.splitOversized(ctx, batch, segments, depth, oversized, owner, addr)
			}
			if errors.Is(err, &ErrBadRequest{}) {
				// If ingestor returns a bad request, we should drop the segments as it means we're sending something
				// that won't be accepted.  Retrying will continue indefinitely.  In this case, just drop the file
				// and log the error.
				logger.Errorf("Failed to transfer segment %s to %s@%s: %s.  Dropping segments.", filename, owner, addr, err)
				if err := r.remove(batch, segments); err != nil {
					logger.Errorf("Failed to remove segment: %s", err)
				}
				return nil
			} else if errors.Is(err, ErrSegmentExists) {
				// Segment already exists, remove our side so we don't keep retrying.
				if err := r.remove(batch, segments); err != nil {
					logger.Errorf("Failed to remove segment: %s", err)
				}
				return nil
			} else if errors.Is(err, ErrSegmentLocked) {
				// The owner's segment for the table was busy for longer than it waits.  That clears in milliseconds, so
				// retry soon rather than after the backoff for failures; batches that arrive meanwhile are merged in.
				batch.RetryAfter(lockedRetryDelay())
				return nil
			} else if errors.Is(err, ErrPeerOverloaded) {
				// Ingestor is overloaded, mark the peer as unhealthy and retry no sooner than it asked.
				var retryAfter time.Duration
				if overloaded, ok := errors.AsType[*PeerOverloadedError](err); ok {
					retryAfter = overloaded.RetryAfter
				}
				r.Health.SetPeerUnhealthyFor(owner, retryAfter)
				return fmt.Errorf("transfer segment %s to %s: %w", filename, addr, err)
			}
			// Unknown error, assume it's transient and retry after some backoff.
			r.Health.SetPeerUnhealthy(owner)
			return err
		}

		r.Health.SetPeerHealthy(owner)
		if r.transferLatency != nil {
			var oldest time.Time
			for _, seg := range segments {
				if oldest.IsZero() || seg.CreatedAt.Before(oldest) {
					oldest = seg.CreatedAt
				}
			}
			r.transferLatency.WithLabelValues(db).Observe(time.Since(oldest).Seconds())
		}

		if logger.IsDebug() {
			for _, seg := range segments {
				logger.Debugf("Transferred %s as %s to %s addr=%s duration=%s ", seg.Path, filename, owner, addr, time.Since(start).String())
			}
		}

		if err := r.remove(batch, segments); err != nil {
			logger.Errorf("Failed to batch segment: %s", err)
		}

		return nil
	}()
}

// splitOversized halves a batch the destination cannot accept and retries each
// half. A single segment that still does not fit cannot be resolved by
// splitting or by draining, so it is dropped: retaining it would occupy the
// destination's budget indefinitely and block data that can be delivered.
func (r *replicator) splitOversized(ctx context.Context, batch *Batch, segments []wal.SegmentInfo, depth int, oversized *wal.SegmentTooLargeError, owner, addr string) error {
	if len(segments) <= 1 || depth >= maxSplitDepth {
		metrics.IngestorUndeliverableSegments.WithLabelValues(oversized.Destination.Database, oversized.Destination.Table).Inc()
		logger.Errorf("Dropping undeliverable segment %s for %s@%s: %s. The payload exceeds the destination table budget and cannot be split further; raise the table budget or lower max-transfer-size to avoid further loss.",
			segments[0].Path, owner, addr, oversized)
		if err := r.remove(batch, segments); err != nil {
			logger.Errorf("Failed to remove undeliverable segment: %s", err)
		}
		return nil
	}

	mid := len(segments) / 2
	logger.Warnf("Splitting oversized transfer for %s into %d and %d segments: %s",
		oversized.Destination, mid, len(segments)-mid, oversized)

	var errs error
	for _, half := range [][]wal.SegmentInfo{segments[:mid], segments[mid:]} {
		if err := r.send(ctx, batch, half, depth+1); err != nil {
			errs = multierr.Append(errs, err)
		}
	}
	return errs
}

// remove deletes the given segments, which may be a subset of the batch when an
// oversized transfer was split.
func (r *replicator) remove(batch *Batch, segments []wal.SegmentInfo) error {
	if len(segments) == len(batch.Segments) {
		return batch.Remove()
	}
	return batch.RemoveSegments(segments)
}
