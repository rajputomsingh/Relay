package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// DefaultBaseURL is the default Relay API endpoint.
const DefaultBaseURL = "http://localhost:8080"

// Client is the main entry point for interacting with the Relay API.
type Client struct {
	baseURL     string
	apiKey      string
	httpClient  *http.Client
	retryConfig RetryConfig
}

// Option allows configuring the Client.
type Option func(*Client)

// WithBaseURL overrides the default Relay API URL.
func WithBaseURL(url string) Option {
	return func(c *Client) {
		c.baseURL = url
	}
}

// WithHTTPClient overrides the default HTTP client.
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) {
		c.httpClient = hc
	}
}

// NewClient creates a new Relay API client.
func NewClient(apiKey string, opts ...Option) *Client {
	c := &Client{
		baseURL: DefaultBaseURL,
		apiKey:  apiKey,
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
		},
		retryConfig: DefaultRetryConfig,
	}

	for _, opt := range opts {
		opt(c)
	}

	return c
}

// newRequest builds an HTTP request with standard headers.
func (c *Client) newRequest(ctx context.Context, method, path string, body interface{}) (*http.Request, error) {
	u := fmt.Sprintf("%s%s", c.baseURL, path)

	var buf io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal body: %w", err)
		}
		buf = bytes.NewBuffer(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, u, buf)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	// Add this to support retries:
	if body != nil {
		b, _ := json.Marshal(body)
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewBuffer(b)), nil
		}
	}

	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", "relay-go/0.2.0")

	return req, nil
}

// waitForRetry waits for d or until ctx is done, whichever comes first.
// It returns ctx.Err() if the context was cancelled or its deadline expired.
func waitForRetry(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// do executes the request, handling retries and decoding the response.
func (c *Client) do(req *http.Request, v interface{}) error {
	var lastErr error
	ctx := req.Context()

	for attempt := 0; attempt <= c.retryConfig.MaxRetries; attempt++ {
		// Bail out before doing any work if the context is already done.
		if err := ctx.Err(); err != nil {
			return err
		}

		// We need to re-read the body on retries, so we clone the request.
		clonedReq := req.Clone(ctx)
		if req.GetBody != nil {
			body, err := req.GetBody()
			if err != nil {
				return fmt.Errorf("clone request body: %w", err)
			}
			clonedReq.Body = body
		}

		resp, err := c.httpClient.Do(clonedReq)
		if err != nil {
			lastErr = fmt.Errorf("execute request: %w", err)

			// If the context is done, return immediately — no backoff wait.
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}

			// No sleep after the final attempt.
			if attempt == c.retryConfig.MaxRetries {
				break
			}

			if waitErr := waitForRetry(ctx, c.retryConfig.backoff(attempt)); waitErr != nil {
				return waitErr
			}
			continue
		}

		// Check if we need to retry based on status code.
		if isRetryableStatus(resp.StatusCode) && attempt < c.retryConfig.MaxRetries {
			// This response is discarded; the HTTP status determines the retry.
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("retryable status: %d", resp.StatusCode)

			if waitErr := waitForRetry(ctx, c.retryConfig.backoff(attempt)); waitErr != nil {
				return waitErr
			}
			continue
		}

		// Non-retryable error, or success: process and return.
		defer func() {
			// Cleanup must not replace the response status or decoding error.
			_ = resp.Body.Close()
		}()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return parseError(resp)
		}

		if v != nil {
			if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
				return fmt.Errorf("decode response: %w", err)
			}
		}

		return nil
	}

	return fmt.Errorf("max retries exceeded: %w", lastErr)
}
