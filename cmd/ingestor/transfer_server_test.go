package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// transferWithHeader sends a request with a header of size bytes to the transfer server and returns its status.
func transferWithHeader(t *testing.T, size int) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := newTransferServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusAccepted) }))
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	req, err := http.NewRequest("POST", "http://"+ln.Addr().String()+"/transfer", strings.NewReader("x"))
	require.NoError(t, err)
	req.Header.Set("X-Pad", strings.Repeat("a", size))
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	return resp.StatusCode
}

// The transfer server accepts headers up to 64 KB, which bounds what each connection can hold before its request is
// admitted.
func TestTransferServerHeaderLimit(t *testing.T) {
	require.Equal(t, 64<<10, transferMaxHeaderBytes)
	require.Equal(t, http.StatusAccepted, transferWithHeader(t, 32<<10))
	require.Equal(t, http.StatusRequestHeaderFieldsTooLarge, transferWithHeader(t, 128<<10))
}

func TestTransferRetiresReusedConnectionDuringRoutingDelay(t *testing.T) {
	var draining atomic.Bool
	handler := retireTransferConnections(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/signal" {
			draining.Store(true)
		}
		w.WriteHeader(http.StatusAccepted)
	}, &draining)
	server := httptest.NewServer(handler)
	defer server.Close()

	request := func(path string) (reused, closeConn bool) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, server.URL+path, nil)
		require.NoError(t, err)
		trace := &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused },
		}
		resp, err := server.Client().Do(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusAccepted, resp.StatusCode)
		return reused, resp.Close
	}

	reused, closeConn := request("/transfer")
	require.False(t, reused)
	require.False(t, closeConn)

	reused, closeConn = request("/signal")
	require.True(t, reused)
	require.True(t, closeConn)

	reused, closeConn = request("/transfer")
	require.False(t, reused)
	require.True(t, closeConn)
}

func TestIngestorTransferServerShutdown(t *testing.T) {
	for _, tc := range []struct {
		name  string
		delay time.Duration
	}{
		{name: "routing delay", delay: time.Second},
		{name: "no delay"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			uploadStarted := make(chan struct{})
			finishUpload := make(chan struct{}, 1)
			endDelay := make(chan struct{}, 1)
			transferServer := newIngestorTransferServer(
				func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				},
				func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Has("inflight") {
						close(uploadStarted)
						select {
						case <-finishUpload:
						case <-ctx.Done():
							return
						}
					}
					if _, err := io.Copy(io.Discard, r.Body); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					w.WriteHeader(http.StatusAccepted)
				},
				tc.delay,
			)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer transferServer.server.Close()
			serveDone := make(chan error, 1)
			go func() { serveDone <- transferServer.server.Serve(ln) }()

			transport := &http.Transport{}
			defer transport.CloseIdleConnections()
			client := &http.Client{Transport: transport}
			request := func(client *http.Client, method, path string, body io.Reader) (*http.Response, error) {
				req, err := http.NewRequestWithContext(ctx, method, "http://"+ln.Addr().String()+path, body)
				if err != nil {
					return nil, err
				}
				resp, err := client.Do(req)
				if err == nil {
					defer resp.Body.Close()
					_, err = io.Copy(io.Discard, resp.Body)
				}
				return resp, err
			}
			resp, err := request(client, http.MethodGet, "/readyz", nil)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, resp.StatusCode)

			type uploadResult struct {
				response *http.Response
				err      error
			}
			uploadDone := make(chan uploadResult, 1)
			go func() {
				resp, err := request(client, http.MethodPost, "/transfer?inflight", strings.NewReader("in flight"))
				uploadDone <- uploadResult{resp, err}
			}()
			select {
			case <-uploadStarted:
			case <-ctx.Done():
				t.Fatal("upload did not reach the handler")
			}

			waitStarted := make(chan time.Duration, 1)
			shutdownDone := make(chan error, 1)
			go func() {
				shutdownDone <- transferServer.shutdown(5*time.Second, func(delay time.Duration) {
					waitStarted <- delay
					select {
					case <-endDelay:
					case <-ctx.Done():
					}
				})
			}()

			if tc.delay > 0 {
				select {
				case delay := <-waitStarted:
					require.Equal(t, tc.delay, delay)
				case <-ctx.Done():
					t.Fatal("shutdown did not enter the routing delay")
				}

				resp, err := request(client, http.MethodGet, "/readyz", nil)
				require.NoError(t, err)
				require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)

				freshTransport := &http.Transport{}
				defer freshTransport.CloseIdleConnections()
				freshClient := &http.Client{Transport: freshTransport}
				resp, err = request(freshClient, http.MethodPost, "/transfer", strings.NewReader("fresh upload"))
				require.NoError(t, err)
				require.Equal(t, http.StatusAccepted, resp.StatusCode)
				require.True(t, resp.Close)
			} else {
				select {
				case <-waitStarted:
					t.Fatal("zero-delay shutdown entered the routing wait")
				case err := <-serveDone:
					require.ErrorIs(t, err, http.ErrServerClosed)
				case <-ctx.Done():
					t.Fatal("zero-delay shutdown did not close the listener")
				}
			}

			finishUpload <- struct{}{}
			select {
			case result := <-uploadDone:
				require.NoError(t, result.err)
				require.Equal(t, http.StatusAccepted, result.response.StatusCode)
				if tc.delay > 0 {
					require.True(t, result.response.Close)
				}
			case <-ctx.Done():
				t.Fatal("in-flight upload did not finish")
			}

			if tc.delay > 0 {
				select {
				case err := <-serveDone:
					t.Fatalf("listener closed during the routing delay: %v", err)
				default:
				}
				endDelay <- struct{}{}
				select {
				case err := <-serveDone:
					require.ErrorIs(t, err, http.ErrServerClosed)
				case <-ctx.Done():
					t.Fatal("listener stayed open after the routing delay")
				}
			}

			select {
			case err := <-shutdownDone:
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatal("server shutdown did not finish")
			}
		})
	}
}
