package fetch

import (
	"context"
	"fmt"
	"io"
	"net/http"
)

// DefaultMaxHTMLBytes bounds a page. DTEK's pages have about 1 MiB, and parsing takes many times the size of the page.
const DefaultMaxHTMLBytes = 3 << 20

// Fetcher retrieves raw HTML for a target shutdowns page URL.
type Fetcher interface {
	Name() string
	Fetch(ctx context.Context, targetURL string) (string, error)
}

// HTTPFetcher fetches pages via standard net/http requests.
type HTTPFetcher struct {
	client    *http.Client
	userAgent string
	maxBytes  int64
}

// NewHTTP creates a plain HTTP fetcher with a bounded response size.
func NewHTTP(userAgent string, maxBytes int64) *HTTPFetcher {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxHTMLBytes
	}
	return &HTTPFetcher{
		client:    &http.Client{},
		userAgent: userAgent,
		maxBytes:  maxBytes,
	}
}

func (f *HTTPFetcher) Name() string { return "http" }

func (f *HTTPFetcher) Fetch(ctx context.Context, targetURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return "", fmt.Errorf("build http request: %w", err)
	}
	if f.userAgent != "" {
		req.Header.Set("User-Agent", f.userAgent)
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "uk,en;q=0.8")

	resp, err := f.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("http get %s: %w", targetURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("http get %s: unexpected status %d", targetURL, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, f.maxBytes+1))
	if err != nil {
		return "", fmt.Errorf("read http response %s: %w", targetURL, err)
	}
	if int64(len(body)) > f.maxBytes {
		return "", fmt.Errorf("http response %s exceeds %d byte limit", targetURL, f.maxBytes)
	}
	return string(body), nil
}
