package cluster

import (
	"context"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Azure/adx-mon/pkg/wal"
	"github.com/stretchr/testify/require"
)

// timedTransfer sends one batch and reports how long it held a worker and whether the batch was removed.
// The server stays open after handler returns so a handler that stalls the transfer does not implicitly respond.
func timedTransfer(t *testing.T, size int, peerTransfer bool, handler http.HandlerFunc) (time.Duration, bool) {
	t.Helper()
	release := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler(w, r)
		<-release
	}))
	defer s.Close()
	defer close(release)

	rep, err := NewReplicator(ReplicatorOpts{
		Partitioner:  &fakePartitioner{owner: "remote", addr: s.URL},
		Health:       NewHealth(HealthOpts{}),
		Hostname:     "local",
		DisableGzip:  true,
		PeerTransfer: peerTransfer,
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, rep.Open(ctx))
	defer rep.Close()

	seg, err := wal.NewSegment(t.TempDir(), "DB_Table")
	require.NoError(t, err)
	payload := make([]byte, size)
	_, _ = rand.Read(payload)
	_, err = seg.Write(ctx, payload)
	require.NoError(t, err)
	require.NoError(t, seg.Close())

	batch := &Batch{Database: "DB", Table: "Table", Segments: []wal.SegmentInfo{seg.Info()}, batcher: &fakeBatcher{}}
	start := time.Now()
	rep.TransferQueue() <- batch
	require.Eventually(t, batch.IsReleased, time.Minute, 10*time.Millisecond)
	return time.Since(start), batch.IsRemoved()
}

// A peer that receives the body but never responds releases the worker after the response header timeout.
func TestReplicatorAbandonsPeerThatDoesNotRespond(t *testing.T) {
	defer func(d time.Duration) { transferResponseHeaderTimeout = d }(transferResponseHeaderTimeout)
	transferResponseHeaderTimeout = 500 * time.Millisecond

	held, removed := timedTransfer(t, 1024, false, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
	})
	require.False(t, removed)
	t.Logf("a peer that never responded held the worker for %s", held.Round(100*time.Millisecond))
	require.Less(t, held, 3*time.Second)
}

// A peer that stops reading the body releases the worker once the transfer exceeds the time its size allows.
func TestReplicatorAbandonsPeerThatStopsReading(t *testing.T) {
	defer func(d time.Duration, r int64) { transferBaseTimeout, transferMinBytesPerSecond = d, r }(transferBaseTimeout, transferMinBytesPerSecond)
	transferBaseTimeout, transferMinBytesPerSecond = 500*time.Millisecond, 1<<30

	held, removed := timedTransfer(t, 32<<20, true, func(w http.ResponseWriter, r *http.Request) {
		_, _ = r.Body.Read(make([]byte, 1))
	})
	require.False(t, removed)
	t.Logf("a peer that stopped reading a 32MB transfer held the worker for %s", held.Round(100*time.Millisecond))
	require.Less(t, held, 3*time.Second)
}

func TestReplicatorCollectorTransferIgnoresSizeBasedDeadline(t *testing.T) {
	defer func(d time.Duration) { transferBaseTimeout = d }(transferBaseTimeout)
	transferBaseTimeout = 50 * time.Millisecond

	_, removed := timedTransfer(t, 1024, false, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		// Respond after the peer deadline but before the response header timeout.
		time.Sleep(250 * time.Millisecond)
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusAccepted)
		_ = http.NewResponseController(w).Flush()
	})
	require.True(t, removed, "collector should accept the response after the peer deadline")
}

func TestTransferTimeoutScalesWithSize(t *testing.T) {
	require.Equal(t, 5*time.Second, transferTimeout(0))
	require.Equal(t, 15*time.Second, transferTimeout(100<<20))
}

// A deadline that fires after the peer accepted a transfer must not turn the success into a timeout, or the segments
// would be kept and sent again.
func TestTransferErrorKeepsSuccessAfterDeadline(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(errTransferTimeout)

	require.NoError(t, transferError(ctx, 0, nil))

	err := transferError(ctx, 0, context.Canceled)
	require.ErrorIs(t, err, errTransferTimeout)
	require.ErrorIs(t, err, context.Canceled)
}

// Waiting for a connection behind other transfers to the same peer does not count against a transfer's deadline, so
// a busy but healthy peer is not marked unhealthy.
func TestTransferDeadlineExcludesConnectionWait(t *testing.T) {
	defer func(d time.Duration) { transferBaseTimeout = d }(transferBaseTimeout)
	transferBaseTimeout = time.Second

	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(800 * time.Millisecond)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer s.Close()

	health := NewHealth(HealthOpts{})
	rep, err := NewReplicator(ReplicatorOpts{
		Partitioner:            &fakePartitioner{owner: "remote", addr: s.URL},
		Health:                 health,
		Hostname:               "local",
		MaxTransferConcurrency: 10,
		DisableGzip:            true,
		PeerTransfer:           true,
	})
	require.NoError(t, err)
	ctx := t.Context()
	require.NoError(t, rep.Open(ctx))
	defer rep.Close()

	// Ten transfers share the default five connections per peer, so the second five wait about 800ms for one.
	dir := t.TempDir()
	var batches []*Batch
	for i := range 10 {
		seg, err := wal.NewSegment(dir, "DB_Table"+string(rune('A'+i)))
		require.NoError(t, err)
		_, err = seg.Write(ctx, []byte("payload"))
		require.NoError(t, err)
		require.NoError(t, seg.Close())
		b := &Batch{Database: "DB", Table: "Table" + string(rune('A'+i)), Segments: []wal.SegmentInfo{seg.Info()}, batcher: &fakeBatcher{}}
		batches = append(batches, b)
		rep.TransferQueue() <- b
	}
	start := time.Now()
	for _, b := range batches {
		require.Eventually(t, b.IsReleased, 10*time.Second, 10*time.Millisecond)
		require.True(t, b.IsRemoved(), "a transfer waiting for a connection timed out")
	}
	t.Logf("10 transfers over 5 connections delivered in %s", time.Since(start).Round(100*time.Millisecond))
	require.Greater(t, time.Since(start), transferBaseTimeout, "the second wave should have waited for a connection")
	require.True(t, health.IsPeerHealthy("remote"))
}
