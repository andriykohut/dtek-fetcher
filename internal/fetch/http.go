package fetch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"

	"github.com/andriykohut/outages-fetcher/internal/parse"
)

// DefaultMaxHTMLBytes bounds a page. DTEK's pages have about 1 MiB, and parsing takes many times the size of the page.
const DefaultMaxHTMLBytes = 3 << 20

// Fetcher retrieves raw HTML for a target shutdowns page URL.
type Fetcher interface {
	Name() string
	Fetch(ctx context.Context, targetURL string) (string, error)
}

var sessionMeta = regexp.MustCompile(`<meta name="(csrf-token|ajaxUrl)" content="([^"]*)"`)

// HTTPFetcher fetches pages via standard net/http requests. It is not safe for concurrent use.
type HTTPFetcher struct {
	userAgent string
	maxBytes  int64
	sessions  map[string]session // by page URL
}

// session is what a page gives for later requests to its site.
type session struct {
	client    *http.Client
	csrfToken string
	ajaxURL   string
}

// NewHTTP creates a plain HTTP fetcher with a bounded response size.
func NewHTTP(userAgent string, maxBytes int64) *HTTPFetcher {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxHTMLBytes
	}
	return &HTTPFetcher{
		userAgent: userAgent,
		maxBytes:  maxBytes,
		sessions:  make(map[string]session),
	}
}

func (f *HTTPFetcher) Name() string { return "http" }

// Fetch loads the page as a new visitor: cookies last from its first redirect until the next Fetch of the same page.
func (f *HTTPFetcher) Fetch(ctx context.Context, targetURL string) (string, error) {
	delete(f.sessions, targetURL)
	jar, err := cookiejar.New(nil)
	if err != nil {
		return "", fmt.Errorf("create cookie jar: %w", err)
	}
	client := &http.Client{Jar: jar}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return "", fmt.Errorf("build http request: %w", err)
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")

	body, err := f.do(client, req)
	if err != nil {
		return "", err
	}
	f.sessions[targetURL] = newSession(client, body)
	return string(body), nil
}

// Unchanged reports whether the schedule of a page still has the update time factUpdate. It sends the small request
// with which the page itself looks for a new schedule, in the session of the last Fetch of pageURL, and fails without
// one. The answer says nothing about the banner.
func (f *HTTPFetcher) Unchanged(ctx context.Context, pageURL, factUpdate string) (bool, error) {
	s := f.sessions[pageURL]
	if s.csrfToken == "" || s.ajaxURL == "" {
		return false, errors.New("no session for a check")
	}
	base, err := url.Parse(pageURL)
	if err != nil {
		return false, fmt.Errorf("parse page url: %w", err)
	}
	target, err := base.Parse(s.ajaxURL)
	if err != nil {
		return false, fmt.Errorf("parse ajax url: %w", err)
	}

	form := url.Values{"method": {"checkDisconUpdate"}, "update": {factUpdate}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return false, fmt.Errorf("build http request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("X-CSRF-Token", s.csrfToken)

	body, err := f.do(s.client, req)
	if err != nil {
		return false, err
	}
	var answer map[string]json.RawMessage
	if err := json.Unmarshal(body, &answer); err != nil {
		if parse.IsBotCheck(string(body)) {
			return false, parse.ErrBotCheck
		}
		return false, fmt.Errorf("decode check: %w", err)
	}
	// An answer with anything beside the bare false is not known to mean "no change".
	return len(answer) == 1 && string(answer["result"]) == "false", nil
}

func (f *HTTPFetcher) do(client *http.Client, req *http.Request) ([]byte, error) {
	if f.userAgent != "" {
		req.Header.Set("User-Agent", f.userAgent)
	}
	req.Header.Set("Accept-Language", "uk,en;q=0.8")

	name := fmt.Sprintf("http %s %s", strings.ToLower(req.Method), req.URL)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s: unexpected status %d", name, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, f.maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%s: read response: %w", name, err)
	}
	if int64(len(body)) > f.maxBytes {
		return nil, fmt.Errorf("%s: response exceeds %d byte limit", name, f.maxBytes)
	}
	return body, nil
}

func newSession(client *http.Client, page []byte) session {
	s := session{client: client}
	for _, m := range sessionMeta.FindAllSubmatch(page, -1) {
		value := html.UnescapeString(string(m[2]))
		if string(m[1]) == "ajaxUrl" {
			s.ajaxURL = value
		} else {
			s.csrfToken = value
		}
	}
	return s
}
