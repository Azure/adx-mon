package cluster

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/adx-mon/pkg/wal"
	"github.com/stretchr/testify/require"
)

func TestReplicatorTransferHTTPOptions(t *testing.T) {
	tests := []struct {
		name                    string
		maxIdleConnsPerHost     int
		idleConnTimeout         time.Duration
		wantMaxIdleConnsPerHost int
		wantIdleConnTimeout     time.Duration
	}{
		{
			name:                    "defaults",
			wantMaxIdleConnsPerHost: transferConnsPerPeer,
			wantIdleConnTimeout:     90 * time.Second,
		},
		{
			name:                    "configured",
			maxIdleConnsPerHost:     3,
			idleConnTimeout:         2 * time.Minute,
			wantMaxIdleConnsPerHost: 3,
			wantIdleConnTimeout:     2 * time.Minute,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rep, err := NewReplicator(ReplicatorOpts{
				MaxTransferConcurrency:      8,
				TransferMaxIdleConnsPerHost: tt.maxIdleConnsPerHost,
				TransferIdleConnTimeout:     tt.idleConnTimeout,
			})
			require.NoError(t, err)

			r := rep.(*replicator)
			clientOpts := r.cli.opts
			transport := r.cli.httpClient.Transport.(*http.Transport)
			require.Equal(t, tt.wantMaxIdleConnsPerHost, clientOpts.MaxIdleConnsPerHost)
			require.Equal(t, tt.wantIdleConnTimeout, clientOpts.IdleConnTimeout)
			require.Equal(t, tt.wantMaxIdleConnsPerHost, transport.MaxIdleConnsPerHost)
			require.Equal(t, tt.wantIdleConnTimeout, transport.IdleConnTimeout)
			// These settings configure idle pooling only; active transfer limits remain unchanged.
			require.Equal(t, transferConnsPerPeer, clientOpts.MaxConnsPerHost)
			require.Equal(t, 8, clientOpts.MaxIdleConns)
			require.Equal(t, transferConnsPerPeer, transport.MaxConnsPerHost)
			require.Equal(t, 8, transport.MaxIdleConns)
			require.Equal(t, 8, r.transferConcurrency)
		})
	}
}

func TestReplicator_SuccessfulTransfer(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	opts := ReplicatorOpts{
		Partitioner:        &fakePartitioner{owner: "node2", addr: server.URL},
		Health:             &fakeHealthChecker{healthy: true},
		SegmentRemover:     &fakeSegmentRemover{},
		InsecureSkipVerify: true,
		Hostname:           "node1",
		DisableGzip:        true,
	}

	rep, err := NewReplicator(opts)
	require.NoError(t, err)

	ctx := t.Context()

	err = rep.Open(ctx)
	require.NoError(t, err)
	defer rep.Close()

	segmentPath := filepath.Join(os.TempDir(), "DB_Table_1.wal")
	require.NoError(t, os.WriteFile(segmentPath, []byte("test"), 0644))
	batch := &Batch{
		Segments: []wal.SegmentInfo{
			{Path: segmentPath},
		},
		batcher: &fakeBatcher{},
	}

	rep.TransferQueue() <- batch
	time.Sleep(time.Second)

	require.NoError(t, rep.Close())

	require.True(t, batch.IsReleased())
	require.True(t, batch.IsRemoved())
}

func TestReplicator_BadRequestError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte("invalid file name"))
	}))
	defer server.Close()

	opts := ReplicatorOpts{
		Partitioner:        &fakePartitioner{owner: "node2", addr: server.URL},
		Health:             &fakeHealthChecker{healthy: true},
		SegmentRemover:     &fakeSegmentRemover{},
		InsecureSkipVerify: true,
		Hostname:           "node1",
		DisableGzip:        true,
	}

	rep, err := NewReplicator(opts)
	require.NoError(t, err)

	ctx := t.Context()

	err = rep.Open(ctx)
	require.NoError(t, err)
	defer rep.Close()

	segmentPath := filepath.Join(os.TempDir(), "DB_Table_1.wal")
	require.NoError(t, os.WriteFile(segmentPath, []byte("test"), 0644))
	batch := &Batch{
		Segments: []wal.SegmentInfo{
			{Path: segmentPath},
		},
		batcher: &fakeBatcher{},
	}

	rep.TransferQueue() <- batch
	time.Sleep(100 * time.Millisecond)

	require.NoError(t, rep.Close())

	require.True(t, batch.IsReleased())
	require.True(t, batch.IsRemoved())
}

func TestReplicator_SegmentExistsError(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
	}))
	defer server.Close()

	opts := ReplicatorOpts{
		Partitioner:        &fakePartitioner{owner: "node2", addr: server.URL},
		Health:             &fakeHealthChecker{healthy: true},
		SegmentRemover:     &fakeSegmentRemover{},
		InsecureSkipVerify: true,
		Hostname:           "node1",
		DisableGzip:        true,
	}

	rep, err := NewReplicator(opts)
	require.NoError(t, err)

	ctx := t.Context()

	err = rep.Open(ctx)
	require.NoError(t, err)
	defer rep.Close()

	segmentPath := filepath.Join(os.TempDir(), "DB_Table_1.wal")
	require.NoError(t, os.WriteFile(segmentPath, []byte("test"), 0644))
	batch := &Batch{
		Segments: []wal.SegmentInfo{
			{Path: segmentPath},
		},
		batcher: &fakeBatcher{},
	}

	rep.TransferQueue() <- batch
	time.Sleep(100 * time.Millisecond)

	require.NoError(t, rep.Close())

	require.True(t, batch.IsReleased())
	require.True(t, batch.IsRemoved())
}

// A batch the peer reports as locked is released without being removed, so its segments are retried, and the peer
// stays healthy.  The lock clears in milliseconds, so the batch asks to be retried within 100–300 ms.
func TestReplicator_SegmentLockedError(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusLocked)
	}))
	defer server.Close()

	health := NewHealth(HealthOpts{UnhealthyTimeout: time.Minute})
	opts := ReplicatorOpts{
		Partitioner:        &fakePartitioner{owner: "node2", addr: server.URL},
		Health:             health,
		SegmentRemover:     &fakeSegmentRemover{},
		InsecureSkipVerify: true,
		Hostname:           "node1",
		DisableGzip:        true,
	}

	rep, err := NewReplicator(opts)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	err = rep.Open(ctx)
	require.NoError(t, err)
	defer rep.Close()

	segmentPath := filepath.Join(t.TempDir(), "DB_Table_1.wal")
	require.NoError(t, os.WriteFile(segmentPath, []byte("test"), 0644))
	batch := &Batch{
		Segments: []wal.SegmentInfo{
			{Path: segmentPath},
		},
		batcher: &fakeBatcher{},
	}

	rep.TransferQueue() <- batch
	require.Eventually(t, batch.IsReleased, time.Second, 10*time.Millisecond)

	require.NoError(t, rep.Close())

	require.False(t, batch.IsRemoved())
	require.FileExists(t, segmentPath)
	require.True(t, health.IsPeerHealthy("node2"))
	batch.mu.Lock()
	require.GreaterOrEqual(t, batch.retryDelay, 100*time.Millisecond)
	require.Less(t, batch.retryDelay, 300*time.Millisecond)
	batch.mu.Unlock()
}

func TestReplicator_PeerOverloadedError(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	opts := ReplicatorOpts{
		Partitioner:        &fakePartitioner{owner: "node2", addr: server.URL},
		Health:             &fakeHealthChecker{healthy: true},
		SegmentRemover:     &fakeSegmentRemover{},
		InsecureSkipVerify: true,
		Hostname:           "node1",
		DisableGzip:        true,
	}

	rep, err := NewReplicator(opts)
	require.NoError(t, err)

	ctx := t.Context()

	err = rep.Open(ctx)
	require.NoError(t, err)
	defer rep.Close()

	segmentPath := filepath.Join(os.TempDir(), "DB_Table_1.wal")
	require.NoError(t, os.WriteFile(segmentPath, []byte("test"), 0644))
	batch := &Batch{
		Segments: []wal.SegmentInfo{
			{Path: segmentPath},
		},
		batcher: &fakeBatcher{},
	}

	rep.TransferQueue() <- batch
	time.Sleep(100 * time.Millisecond)

	require.NoError(t, rep.Close())

	require.True(t, batch.IsReleased())
	require.False(t, batch.IsRemoved())

}

func TestReplicator_UnknownError(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("internal server error"))
	}))
	defer server.Close()

	opts := ReplicatorOpts{
		Partitioner:        &fakePartitioner{owner: "node2", addr: server.URL},
		Health:             &fakeHealthChecker{healthy: true},
		SegmentRemover:     &fakeSegmentRemover{},
		InsecureSkipVerify: true,
		Hostname:           "node1",
		DisableGzip:        true,
	}

	rep, err := NewReplicator(opts)
	require.NoError(t, err)

	ctx := t.Context()

	err = rep.Open(ctx)
	require.NoError(t, err)
	defer rep.Close()

	segmentPath := filepath.Join(os.TempDir(), "DB_Table_1.wal")
	require.NoError(t, os.WriteFile(segmentPath, []byte("test"), 0644))
	batch := &Batch{
		Segments: []wal.SegmentInfo{
			{Path: segmentPath},
		},
		batcher: &fakeBatcher{},
	}

	rep.TransferQueue() <- batch
	time.Sleep(100 * time.Millisecond)

	require.NoError(t, rep.Close())

	require.True(t, batch.IsReleased())
	require.False(t, batch.IsRemoved())

}

func TestReplicator_TransfersRealtimeBatches(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	rep, err := NewReplicator(ReplicatorOpts{
		Partitioner:        &fakePartitioner{owner: "node2", addr: server.URL},
		Health:             &fakeHealthChecker{healthy: true},
		SegmentRemover:     &fakeSegmentRemover{},
		InsecureSkipVerify: true,
		Hostname:           "node1",
		DisableGzip:        true,
	})
	require.NoError(t, err)
	require.NotEqual(t, rep.TransferQueue(), rep.RealtimeTransferQueue())
	require.NoError(t, rep.Open(context.Background()))

	segmentPath := filepath.Join(t.TempDir(), "DB_Table_1.wal")
	require.NoError(t, os.WriteFile(segmentPath, []byte("test"), 0644))
	batch := &Batch{
		Segments: []wal.SegmentInfo{{Path: segmentPath}},
		batcher:  &fakeBatcher{},
	}

	rep.RealtimeTransferQueue() <- batch
	require.Eventually(t, batch.IsRemoved, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, rep.Close())
	require.True(t, batch.IsReleased())
}

func TestReplicator_SingleWorkerProcessesBothQueues(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	rep, err := NewReplicator(ReplicatorOpts{
		Partitioner:            &fakePartitioner{owner: "node2", addr: server.URL},
		Health:                 &fakeHealthChecker{healthy: true},
		SegmentRemover:         &fakeSegmentRemover{},
		InsecureSkipVerify:     true,
		Hostname:               "node1",
		DisableGzip:            true,
		MaxTransferConcurrency: 1,
	})
	require.NoError(t, err)
	require.NoError(t, rep.Open(context.Background()))

	dir := t.TempDir()
	newBatch := func(name string) *Batch {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte("test"), 0644))
		return &Batch{Segments: []wal.SegmentInfo{{Path: path}}, batcher: &fakeBatcher{}}
	}
	queued, realtime := newBatch("DB_Queued_1.wal"), newBatch("DB_Realtime_1.wal")
	rep.TransferQueue() <- queued
	rep.RealtimeTransferQueue() <- realtime

	require.Eventually(t, func() bool { return queued.IsRemoved() && realtime.IsRemoved() }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, rep.Close())
}

// TestReplicator_Close_ ReleasesIdleConnections verifies that
// replicator.Close() releases the idle keep-alive connections the transfer
// client holds to peers. Without the fix, the connection established by a
// transfer persists on the server side until the transport's 90s
// IdleConnTimeout fires.
func TestReplicator_Close_ReleasesIdleConnections(t *testing.T) {
	var openConns atomic.Int64
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ln := &trackingListener{Listener: raw, open: &openConns}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	server.Listener = ln
	server.Start()
	defer server.Close()

	rep, err := NewReplicator(ReplicatorOpts{
		Partitioner:            &fakePartitioner{owner: "node2", addr: server.URL},
		Health:                 &fakeHealthChecker{healthy: true},
		SegmentRemover:         &fakeSegmentRemover{},
		Hostname:               "node1",
		DisableGzip:            true,
		MaxTransferConcurrency: 1,
	})
	require.NoError(t, err)
	require.NoError(t, rep.Open(t.Context()))

	dir := t.TempDir()
	path := filepath.Join(dir, "DB_T_1.wal")
	require.NoError(t, os.WriteFile(path, []byte("test"), 0o644))
	batch := &Batch{Segments: []wal.SegmentInfo{{Path: path}}, batcher: &fakeBatcher{}}
	rep.TransferQueue() <- batch
	require.Eventually(t, batch.IsRemoved, 5*time.Second, 10*time.Millisecond)

	// One keep-alive connection should be open to the peer.
	require.Eventually(t, func() bool { return openConns.Load() == 1 }, time.Second, 10*time.Millisecond)

	require.NoError(t, rep.Close())

	// Close must release the idle keep-alive connection.
	require.Eventually(t, func() bool { return openConns.Load() == 0 }, 2*time.Second, 10*time.Millisecond,
		"idle connection was not released by replicator.Close; it will leak until the transport's IdleConnTimeout fires")
}
