// Package upstream talks to the TMDB v3 API and image CDN.
package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const maxJSONBody = 16 << 20

// JSONResponse is a completed upstream JSON response.
type JSONResponse struct {
	Status      int
	Body        []byte
	ContentType string
	ETag        string
	RetryAfter  int
}

// Client is a TMDB HTTP client.
type Client struct {
	apiBase   string
	imageBase string
	token     string
	http      *http.Client
}

// New creates a Client. timeout applies to each upstream request.
func New(apiBase, imageBase, token string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 100
	transport.MaxIdleConnsPerHost = 32
	transport.IdleConnTimeout = 90 * time.Second
	return &Client{
		apiBase:   strings.TrimRight(apiBase, "/"),
		imageBase: strings.TrimRight(imageBase, "/"),
		token:     token,
		http: &http.Client{
			Timeout:   timeout,
			Transport: transport,
		},
	}
}

// FetchJSON performs a GET against the TMDB API and returns the full response.
func (c *Client) FetchJSON(ctx context.Context, path, query string) (*JSONResponse, error) {
	u := c.apiBase + path
	if query != "" {
		u += "?" + query
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONBody))
	if err != nil {
		return nil, err
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json; charset=utf-8"
	}
	return &JSONResponse{
		Status:      resp.StatusCode,
		Body:        body,
		ContentType: ct,
		ETag:        resp.Header.Get("ETag"),
		RetryAfter:  parseRetryAfter(resp.Header.Get("Retry-After")),
	}, nil
}

// FetchImage opens a streaming GET against the TMDB image CDN. The caller must
// close the response body.
func (c *Client) FetchImage(ctx context.Context, size, file string) (*http.Response, error) {
	u := c.imageBase + "/" + size + "/" + file
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "image/*")
	return c.http.Do(req)
}

func parseRetryAfter(v string) int {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return n
	}
	return 0
}

// IsTimeout reports whether err represents an upstream timeout.
func IsTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return false
}

// IsCanceled reports whether err was caused by caller cancellation.
func IsCanceled(err error) bool {
	return errors.Is(err, context.Canceled)
}

func (c *Client) String() string {
	return fmt.Sprintf("upstream(api=%s image=%s)", c.apiBase, c.imageBase)
}
