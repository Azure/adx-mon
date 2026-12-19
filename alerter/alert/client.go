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

// maxErrorBodyBytes caps the diagnostic body length retained on a non-201 StatusError.
const maxErrorBodyBytes = 4 * 1024

var (
	// ErrTooManyRequests is returned when a given alert is sent too many times.
	ErrTooManyRequests = errors.New("too many requests")
)

// StatusError represents a non-201, non-429 HTTP response from a notification endpoint.
type StatusError struct {
	StatusCode int
	Status     string
	Body       string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("write failed: %s:%s", e.Status, e.Body)
}

// Retryable reports whether this HTTP status represents a transient server error (5xx).
func (e *StatusError) Retryable() bool {
	return e.StatusCode >= http.StatusInternalServerError && e.StatusCode <= 599
}

type nonRetryableError struct {
	err error
}

func (e *nonRetryableError) Error() string { return e.err.Error() }
func (e *nonRetryableError) Unwrap() error { return e.err }
func (e *nonRetryableError) Retryable() bool {
	return false
}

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
		return &nonRetryableError{err: fmt.Errorf("marshal alert: %w", err)}
	}

	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(b))
	if err != nil {
		return &nonRetryableError{err: fmt.Errorf("new request: %w", err)}
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "adx-mon-alerter")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("http post: %w", err)
	}
	defer func() {
		io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusCreated {
		if resp.StatusCode == http.StatusTooManyRequests {
			return ErrTooManyRequests
		}

		// The status decides retries, so a body cut short still returns a StatusError.
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		return &StatusError{StatusCode: resp.StatusCode, Status: resp.Status, Body: string(body)}
	}
	return nil
}
