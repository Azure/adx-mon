package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Limit the work done for connection reuse. Response bytes are never diagnostics.
const maxDrainBytes = 4 * 1024

const invalidEndpointURL = "invalid notification endpoint URL"

var (
	// ErrTooManyRequests is returned when a given alert is sent too many times.
	ErrTooManyRequests = errors.New("too many requests")
)

// StatusError represents a non-201, non-429 HTTP response from a notification endpoint.
type StatusError struct {
	StatusCode int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("write failed: HTTP %d", e.StatusCode)
}

// Retryable reports whether this HTTP status represents a transient server error (5xx).
func (e *StatusError) Retryable() bool {
	return e.StatusCode >= http.StatusInternalServerError && e.StatusCode <= 599
}

// deliveryError keeps URL-bearing causes available to errors.Is/As, not in log messages.
type deliveryError struct {
	message   string
	cause     error
	retryable bool
}

func (e *deliveryError) Error() string   { return e.message }
func (e *deliveryError) Unwrap() error   { return e.cause }
func (e *deliveryError) Retryable() bool { return e.retryable }

// Client is a client for alert notification services. Notification services implement the JSON http API
// to receive alerts from the alerter service.
type Client struct {
	httpClient *http.Client
}

func NewClient(timeout time.Duration) (*Client, error) {
	return NewClientWithConcurrency(timeout, 100)
}

// NewClientWithConcurrency creates a notification HTTP client with its own isolated *http.Transport
// sized to at least max(100, concurrency) connections per host.
func NewClientWithConcurrency(timeout time.Duration, concurrency int) (*Client, error) {
	poolSize := max(100, concurrency)
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConns = poolSize
	t.MaxConnsPerHost = poolSize
	t.MaxIdleConnsPerHost = poolSize
	t.ResponseHeaderTimeout = timeout
	t.IdleConnTimeout = time.Minute

	httpClient := &http.Client{
		Transport: t,
		Timeout:   timeout,
	}

	return &Client{
		httpClient: httpClient,
	}, nil
}

// CloseIdleConnections closes any idle keep-alive connections held by this client's transport.
func (c *Client) CloseIdleConnections() {
	if c != nil && c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

func (c *Client) Create(ctx context.Context, endpoint string, alert Alert) error {
	b, err := json.Marshal(alert)
	if err != nil {
		return &deliveryError{message: "failed to marshal notification", cause: err}
	}

	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(b))
	if err != nil {
		return &deliveryError{message: invalidEndpointURL, cause: err}
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "adx-mon-alerter")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return &deliveryError{message: "notification request failed", cause: err, retryable: true}
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusCreated {
		// Return as soon as headers confirm acceptance; empty bodies still reuse keep-alive on Close.
		return nil
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		// Suppress further sends as soon as the headers arrive, even if the body stalls.
		return ErrTooManyRequests
	}

	// Only the code determines delivery. Even the HTTP reason phrase can echo secrets.
	io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
	return &StatusError{StatusCode: resp.StatusCode}
}
