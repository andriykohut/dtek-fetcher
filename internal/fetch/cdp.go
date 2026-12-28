package fetch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andriykohut/outages-fetcher/internal/parse"
	"github.com/coder/websocket"
)

var (
	errPageTooLarge = errors.New("page exceeds size limit")

	// blockedURLs are the scripts of DTEK's pages. The schedule and the banner are in the page itself. Imperva's check
	// under /_Incapsula_Resource must stay allowed: without it a browser doesn't get the page.
	// Lightpanda doesn't match a pattern with the port ":*" to a URL with the default port.
	blockedURLs = []string{
		"*://*/assets/*",
		"*://*/dist/js/*",
		"*://*/src/js/*",
		"*://*.googletagmanager.com/*",
		"*://*.hotjar.com/*",
	}
)

const (
	defaultCDPSettleTimeout = 5 * time.Second
	defaultCDPPollInterval  = 250 * time.Millisecond
	cdpReadLimitBytes       = 4 * DefaultMaxHTMLBytes // JSON escaping can triple Cyrillic text
	cdpCleanupTimeout       = 5 * time.Second
)

// CDPOptions configures optional behavior of CDPFetcher.
type CDPOptions struct {
	// ResolveIP resolves a non-IP, non-localhost hostname before each connection.
	// Defaults to net.DefaultResolver looking up IPv4 first.
	ResolveIP func(ctx context.Context, host string) (net.IP, error)
	// SettleTimeout bounds how long to wait after Page.loadEventFired for
	// DisconSchedule.fact to appear in the DOM.
	SettleTimeout time.Duration
	// PollInterval controls how often the DOM is sampled while waiting for DisconSchedule.fact.
	PollInterval time.Duration
	// PersistCookies keeps cookies captured from a successful Fetch in memory and injects unexpired
	// ones into each subsequent BrowserContext until ResetSession is called.
	PersistCookies bool
	// Now returns the current time for cookie expiry checks. Defaults to time.Now.
	Now func() time.Time
	// Logger records cookie injection/capture warnings and debug counts (never cookie values).
	// Defaults to discarding logs.
	Logger *slog.Logger
}

type cdpCookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain"`
	Path     string  `json:"path"`
	Expires  float64 `json:"expires"`
	HTTPOnly bool    `json:"httpOnly"`
	Secure   bool    `json:"secure"`
	Session  bool    `json:"session"`
	SameSite string  `json:"sameSite"`
}

// CDPFetcher loads pages through any Chrome DevTools Protocol server
// (such as Lightpanda or remote headless Chrome) using minimal raw CDP commands.
type CDPFetcher struct {
	name           string
	endpoint       string
	resolveIP      func(ctx context.Context, host string) (net.IP, error)
	settleTimeout  time.Duration
	pollInterval   time.Duration
	httpClient     *http.Client
	persistCookies bool
	now            func() time.Time
	logger         *slog.Logger

	mu           sync.Mutex
	cookies      []cdpCookie
	pending      []cdpCookie
	pendingValid bool
}

// NewCDP creates a raw CDP fetcher targeting an http(s):// (with /json/version
// discovery) or direct ws(s):// endpoint.
func NewCDP(name, endpoint string, opts CDPOptions) *CDPFetcher {
	resolve := opts.ResolveIP
	if resolve == nil {
		resolve = defaultResolveIP
	}
	settle := opts.SettleTimeout
	if settle <= 0 {
		settle = defaultCDPSettleTimeout
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = defaultCDPPollInterval
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &CDPFetcher{
		name:           name,
		endpoint:       endpoint,
		resolveIP:      resolve,
		settleTimeout:  settle,
		pollInterval:   poll,
		httpClient:     &http.Client{},
		persistCookies: opts.PersistCookies,
		now:            nowFn,
		logger:         logger,
	}
}

func (f *CDPFetcher) Name() string { return f.name }

// CommitSession promotes cookies captured during the last Fetch into the stored session.
// It is a no-op when PersistCookies is false or when cookie capture did not succeed.
func (f *CDPFetcher) CommitSession() {
	if !f.persistCookies {
		return
	}
	f.mu.Lock()
	var committed int
	updated := f.pendingValid
	if f.pendingValid {
		f.cookies = filterUnexpired(f.pending, f.now())
		committed = len(f.cookies)
	}
	f.pending = nil
	f.pendingValid = false
	f.mu.Unlock()
	if updated {
		f.logger.Debug("cdp session cookies committed", "strategy", f.name, "count", committed)
	}
}

// ResetSession discards all stored and pending session cookies.
func (f *CDPFetcher) ResetSession() {
	if !f.persistCookies {
		return
	}
	f.mu.Lock()
	had := len(f.cookies)
	f.cookies = nil
	f.pending = nil
	f.pendingValid = false
	f.mu.Unlock()
	f.logger.Debug("cdp session cookies reset", "strategy", f.name, "cleared", had)
}

func (f *CDPFetcher) Fetch(ctx context.Context, targetURL string) (string, error) {
	var snapshot []cdpCookie
	if f.persistCookies {
		f.mu.Lock()
		f.pending = nil
		f.pendingValid = false
		snapshot = filterUnexpired(f.cookies, f.now())
		f.mu.Unlock()
	}

	wsURL, err := f.resolveWSURL(ctx)
	if err != nil {
		return "", err
	}

	wsConn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		return "", fmt.Errorf("cdp dial %s: %w", wsURL, err)
	}
	wsConn.SetReadLimit(cdpReadLimitBytes)

	client := newCDPClient(wsConn)
	defer client.close()

	var (
		browserContextID string
		targetID         string
	)
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), cdpCleanupTimeout)
		defer cancel()
		if targetID != "" {
			_, _ = client.call(cleanupCtx, "", "Target.closeTarget", map[string]any{"targetId": targetID})
		}
		if browserContextID != "" {
			_, _ = client.call(cleanupCtx, "", "Target.disposeBrowserContext", map[string]any{"browserContextId": browserContextID})
		}
	}()

	// Create an isolated browser context when supported; fall back to default context otherwise.
	// disposeOnDetach makes the browser close it when the connection ends without the cleanup above.
	var ctxRes struct {
		BrowserContextID string `json:"browserContextId"`
	}
	if raw, err := client.call(ctx, "", "Target.createBrowserContext", map[string]any{"disposeOnDetach": true}); err == nil {
		if err := json.Unmarshal(raw, &ctxRes); err == nil {
			browserContextID = ctxRes.BrowserContextID
		}
	} else if !isCDPMethodError(err) {
		return "", fmt.Errorf("cdp createBrowserContext: %w", err)
	}

	createParams := map[string]any{"url": "about:blank"}
	if browserContextID != "" {
		createParams["browserContextId"] = browserContextID
	}
	rawTarget, err := client.call(ctx, "", "Target.createTarget", createParams)
	if err != nil {
		return "", fmt.Errorf("cdp createTarget: %w", err)
	}
	var targetRes struct {
		TargetID string `json:"targetId"`
	}
	if err := json.Unmarshal(rawTarget, &targetRes); err != nil || targetRes.TargetID == "" {
		return "", fmt.Errorf("cdp createTarget: invalid response %s", string(rawTarget))
	}
	targetID = targetRes.TargetID

	rawAttach, err := client.call(ctx, "", "Target.attachToTarget", map[string]any{
		"targetId": targetID,
		"flatten":  true,
	})
	if err != nil {
		return "", fmt.Errorf("cdp attachToTarget: %w", err)
	}
	var attachRes struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(rawAttach, &attachRes); err != nil || attachRes.SessionID == "" {
		return "", fmt.Errorf("cdp attachToTarget: invalid response %s", string(rawAttach))
	}
	sessionID := attachRes.SessionID

	if _, err := client.call(ctx, sessionID, "Page.enable", map[string]any{}); err != nil && !isCDPMethodError(err) {
		return "", fmt.Errorf("cdp Page.enable: %w", err)
	}

	// Chrome accepts this but blocks nothing without Network.enable, whose events would push Page.loadEventFired out of
	// the client's buffer.
	patterns := make([]map[string]any, len(blockedURLs))
	for i, p := range blockedURLs {
		patterns[i] = map[string]any{"urlPattern": p, "block": true}
	}
	if _, err := client.call(ctx, sessionID, "Network.setBlockedURLs", map[string]any{"urlPatterns": patterns}); err != nil && !isCDPMethodError(err) {
		return "", fmt.Errorf("cdp Network.setBlockedURLs: %w", err)
	}

	if len(snapshot) > 0 {
		if err := f.injectCookies(ctx, client, sessionID, targetURL, snapshot); err != nil {
			return "", fmt.Errorf("cdp setCookies: %w", err)
		}
	}

	if _, err := client.call(ctx, sessionID, "Page.navigate", map[string]any{"url": targetURL}); err != nil {
		return "", fmt.Errorf("cdp Page.navigate: %w", err)
	}

	htmlDoc, err := f.readHTML(ctx, client, sessionID)
	if err != nil {
		return "", err
	}
	if f.persistCookies {
		if captured, ok := f.captureCookies(ctx, client, sessionID, browserContextID, targetURL); ok {
			f.mu.Lock()
			f.pending = captured
			f.pendingValid = true
			f.mu.Unlock()
		}
	}
	return htmlDoc, nil
}

func filterUnexpired(cookies []cdpCookie, now time.Time) []cdpCookie {
	if len(cookies) == 0 {
		return nil
	}
	nowUnix := float64(now.Unix())
	out := make([]cdpCookie, 0, len(cookies))
	for _, c := range cookies {
		if c.Session || c.Expires <= 0 || c.Expires > nowUnix {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func toCookieParam(c cdpCookie, targetURL string, parsedTarget *url.URL) map[string]any {
	param := map[string]any{
		"name":     c.Name,
		"value":    c.Value,
		"httpOnly": c.HTTPOnly,
		"secure":   c.Secure,
	}
	if c.Domain == "" {
		if targetURL != "" {
			param["url"] = targetURL
		}
	} else if !strings.HasPrefix(c.Domain, ".") && parsedTarget != nil &&
		parsedTarget.Scheme != "" && parsedTarget.Host != "" &&
		strings.EqualFold(c.Domain, parsedTarget.Hostname()) {
		// Preserve host-only scoping instead of widening into a domain cookie.
		param["url"] = parsedTarget.Scheme + "://" + parsedTarget.Host
	} else {
		param["domain"] = c.Domain
	}
	if c.Path != "" {
		param["path"] = c.Path
	}
	if !c.Session && c.Expires > 0 {
		param["expires"] = c.Expires
	}
	switch strings.ToLower(strings.TrimSpace(c.SameSite)) {
	case "strict":
		param["sameSite"] = "Strict"
	case "lax":
		param["sameSite"] = "Lax"
	case "none", "no_restriction":
		param["sameSite"] = "None"
	}
	return param
}

func (f *CDPFetcher) injectCookies(ctx context.Context, client *cdpClient, sessionID, targetURL string, cookies []cdpCookie) error {
	parsedTarget, _ := url.Parse(targetURL)
	params := make([]map[string]any, len(cookies))
	for i, c := range cookies {
		params[i] = toCookieParam(c, targetURL, parsedTarget)
	}
	f.logger.Debug("cdp injecting session cookies", "strategy", f.name, "count", len(params))
	if _, err := client.call(ctx, sessionID, "Network.setCookies", map[string]any{"cookies": params}); err == nil {
		return nil
	} else if !isCDPMethodError(err) {
		return err
	} else {
		f.logger.Warn("cdp Network.setCookies failed, falling back to Network.setCookie",
			"strategy", f.name, "count", len(params), "err", err)
	}

	for i, p := range params {
		raw, err := client.call(ctx, sessionID, "Network.setCookie", p)
		if err != nil {
			if !isCDPMethodError(err) {
				return err
			}
			f.logger.Warn("cdp Network.setCookie rejected",
				"strategy", f.name, "cookie", cookies[i].Name, "err", err)
			continue
		}
		var res struct {
			Success *bool `json:"success"`
		}
		if err := json.Unmarshal(raw, &res); err == nil && res.Success != nil && !*res.Success {
			f.logger.Warn("cdp Network.setCookie returned success=false",
				"strategy", f.name, "cookie", cookies[i].Name)
		}
	}
	return nil
}

func (f *CDPFetcher) captureCookies(ctx context.Context, client *cdpClient, sessionID, browserContextID, targetURL string) ([]cdpCookie, bool) {
	params := map[string]any{}
	if browserContextID == "" {
		params["urls"] = []string{targetURL}
	}
	raw, err := client.call(ctx, sessionID, "Network.getCookies", params)
	if err != nil {
		f.logger.Warn("cdp Network.getCookies failed", "strategy", f.name, "err", err)
		return nil, false
	}
	var res struct {
		Cookies []cdpCookie `json:"cookies"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		f.logger.Warn("cdp Network.getCookies decode failed", "strategy", f.name, "err", err)
		return nil, false
	}
	if res.Cookies == nil {
		f.logger.Warn("cdp Network.getCookies missing cookies array", "strategy", f.name)
		return nil, false
	}
	f.logger.Debug("cdp captured session cookies", "strategy", f.name, "count", len(res.Cookies))
	return res.Cookies, true
}

func (f *CDPFetcher) readHTML(ctx context.Context, client *cdpClient, sessionID string) (string, error) {
	var (
		lastHTML    string
		lastErr     error
		loadFired   bool
		settleTimer *time.Timer
		settleC     <-chan time.Time
	)
	defer func() {
		if settleTimer != nil {
			settleTimer.Stop()
		}
	}()

	startSettle := func() bool {
		if loadFired {
			return false
		}
		loadFired = true
		settleTimer = time.NewTimer(f.settleTimeout)
		settleC = settleTimer.C
		return true
	}

	isLoadEvent := func(ev cdpEvent) bool {
		return ev.Method == "Page.loadEventFired" && (ev.SessionID == "" || ev.SessionID == sessionID)
	}

	sample := func() (string, bool, error) {
		htmlStr, err := evaluateOuterHTML(ctx, client, sessionID)
		if err == nil {
			if htmlStr != "" {
				lastHTML = htmlStr
			}
			lastErr = nil
			if parse.HasFactObject(htmlStr) {
				return htmlStr, true, nil
			}
			return "", false, nil
		}
		lastErr = err
		if errors.Is(err, errPageTooLarge) {
			return "", true, fmt.Errorf("cdp evaluate outerHTML: %w", err)
		}
		if ctx.Err() != nil {
			return "", true, ctx.Err()
		}
		select {
		case <-client.done:
			return "", true, client.closedError()
		default:
		}
		return "", false, nil
	}

	drainLoadEvent := func() bool {
		justLoaded := false
		for {
			select {
			case ev := <-client.events:
				if isLoadEvent(ev) && startSettle() {
					justLoaded = true
				}
			default:
				return justLoaded
			}
		}
	}

	if htmlStr, done, err := sample(); done {
		return htmlStr, err
	}

	pollTicker := time.NewTicker(f.pollInterval)
	defer pollTicker.Stop()

	for {
		if drainLoadEvent() {
			if htmlStr, done, err := sample(); done {
				return htmlStr, err
			}
		}

		select {
		case ev := <-client.events:
			if isLoadEvent(ev) && startSettle() {
				if htmlStr, done, err := sample(); done {
					return htmlStr, err
				}
			}
		case <-pollTicker.C:
			if htmlStr, done, err := sample(); done {
				return htmlStr, err
			}
		case <-settleC:
			if htmlStr, done, err := sample(); done {
				return htmlStr, err
			}
			if lastErr != nil && lastHTML == "" {
				return "", fmt.Errorf("cdp evaluate outerHTML: %w", lastErr)
			}
			return lastHTML, nil
		case <-client.done:
			return "", client.closedError()
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

func evaluateOuterHTML(ctx context.Context, client *cdpClient, sessionID string) (string, error) {
	raw, err := client.call(ctx, sessionID, "Runtime.evaluate", map[string]any{
		"expression":    "document.readyState === 'loading' || !document.documentElement ? '' : document.documentElement.outerHTML",
		"returnByValue": true,
	})
	if err != nil {
		return "", err
	}
	var evalRes struct {
		Result struct {
			Type  string `json:"type"`
			Value any    `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &evalRes); err != nil {
		return "", fmt.Errorf("decode Runtime.evaluate: %w", err)
	}
	if evalRes.ExceptionDetails != nil {
		return "", fmt.Errorf("js exception: %s", evalRes.ExceptionDetails.Text)
	}
	s, ok := evalRes.Result.Value.(string)
	if !ok {
		return "", fmt.Errorf("unexpected Runtime.evaluate result type %q", evalRes.Result.Type)
	}
	if len(s) > DefaultMaxHTMLBytes {
		return "", fmt.Errorf("%w (%d bytes)", errPageTooLarge, DefaultMaxHTMLBytes)
	}
	return s, nil
}

func (f *CDPFetcher) resolveWSURL(ctx context.Context) (string, error) {
	u, err := url.Parse(f.endpoint)
	if err != nil {
		return "", fmt.Errorf("invalid cdp endpoint %q: %w", f.endpoint, err)
	}
	resolvedHostPort, err := f.rewriteHostToIP(ctx, u)
	if err != nil {
		return "", err
	}

	switch u.Scheme {
	case "ws", "wss":
		u.Host = resolvedHostPort
		return u.String(), nil

	case "http", "https":
		versionURL := *u
		versionURL.Host = resolvedHostPort
		versionURL.Path = "/json/version"
		versionURL.RawQuery = ""

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, versionURL.String(), nil)
		if err != nil {
			return "", fmt.Errorf("build /json/version request: %w", err)
		}
		resp, err := f.httpClient.Do(req)
		if err != nil {
			return "", fmt.Errorf("cdp discover %s: %w", versionURL.String(), err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			return "", fmt.Errorf("cdp discover %s: status %d: %s", versionURL.String(), resp.StatusCode, strings.TrimSpace(string(body)))
		}
		var meta struct {
			WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&meta); err != nil {
			return "", fmt.Errorf("decode /json/version: %w", err)
		}
		if meta.WebSocketDebuggerURL == "" {
			return "", errors.New("cdp /json/version missing webSocketDebuggerUrl")
		}
		wsParsed, err := url.Parse(meta.WebSocketDebuggerURL)
		if err != nil {
			return "", fmt.Errorf("invalid webSocketDebuggerUrl %q: %w", meta.WebSocketDebuggerURL, err)
		}
		// Keep the resolved IP:port so Chromium accepts the WebSocket Host header too.
		wsParsed.Host = resolvedHostPort
		return wsParsed.String(), nil

	default:
		return "", fmt.Errorf("unsupported cdp endpoint scheme %q", u.Scheme)
	}
}

func (f *CDPFetcher) rewriteHostToIP(ctx context.Context, u *url.URL) (string, error) {
	host := u.Hostname()
	port := u.Port()
	if port == "" {
		switch u.Scheme {
		case "https", "wss":
			port = "443"
		default:
			port = "80"
		}
	}
	if host == "" {
		return "", fmt.Errorf("cdp endpoint %q missing host", u.String())
	}
	if host == "localhost" || net.ParseIP(host) != nil {
		return net.JoinHostPort(host, port), nil
	}
	ip, err := f.resolveIP(ctx, host)
	if err != nil {
		return "", fmt.Errorf("resolve cdp host %q: %w", host, err)
	}
	return net.JoinHostPort(ip.String(), port), nil
}

func defaultResolveIP(ctx context.Context, host string) (net.IP, error) {
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
	if err == nil && len(ips) > 0 {
		return ips[0], nil
	}
	ips, err = net.DefaultResolver.LookupIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("no IP addresses for host %q", host)
	}
	return ips[0], nil
}

// --- Minimal JSON-RPC CDP multiplexing client ---

type cdpProtocolError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *cdpProtocolError) Error() string {
	return fmt.Sprintf("cdp error %d: %s", e.Code, e.Message)
}

func isCDPMethodError(err error) bool {
	var pe *cdpProtocolError
	return errors.As(err, &pe)
}

type cdpEnvelope struct {
	ID        int64             `json:"id,omitempty"`
	SessionID string            `json:"sessionId,omitempty"`
	Method    string            `json:"method,omitempty"`
	Params    json.RawMessage   `json:"params,omitempty"`
	Result    json.RawMessage   `json:"result,omitempty"`
	Error     *cdpProtocolError `json:"error,omitempty"`
}

type cdpEvent struct {
	SessionID string
	Method    string
	Params    json.RawMessage
}

type cdpCallResult struct {
	result json.RawMessage
	err    error
}

type cdpClient struct {
	conn      *websocket.Conn
	nextID    atomic.Int64
	writeMu   sync.Mutex
	mu        sync.Mutex
	pending   map[int64]chan cdpCallResult
	events    chan cdpEvent
	closedErr error
	done      chan struct{}
	cancel    context.CancelFunc
}

func newCDPClient(conn *websocket.Conn) *cdpClient {
	readCtx, cancel := context.WithCancel(context.Background())
	c := &cdpClient{
		conn:    conn,
		pending: make(map[int64]chan cdpCallResult),
		events:  make(chan cdpEvent, 64),
		done:    make(chan struct{}),
		cancel:  cancel,
	}
	go c.readLoop(readCtx)
	return c
}

func (c *cdpClient) readLoop(ctx context.Context) {
	defer close(c.done)
	for {
		_, data, err := c.conn.Read(ctx)
		if err != nil {
			c.failAll(err)
			return
		}
		var env cdpEnvelope
		if err := json.Unmarshal(data, &env); err != nil {
			continue
		}
		if env.ID != 0 {
			c.mu.Lock()
			ch, ok := c.pending[env.ID]
			delete(c.pending, env.ID)
			c.mu.Unlock()
			if ok {
				if env.Error != nil {
					ch <- cdpCallResult{err: env.Error}
				} else {
					ch <- cdpCallResult{result: env.Result}
				}
			}
			continue
		}
		if env.Method != "" {
			select {
			case c.events <- cdpEvent{SessionID: env.SessionID, Method: env.Method, Params: env.Params}:
			default:
				// Drop noisy CDP events when buffer is full.
			}
		}
	}
}

func (c *cdpClient) failAll(err error) {
	c.mu.Lock()
	if c.closedErr == nil {
		c.closedErr = err
	}
	for id, ch := range c.pending {
		ch <- cdpCallResult{err: c.closedErr}
		delete(c.pending, id)
	}
	c.mu.Unlock()
}

func (c *cdpClient) call(ctx context.Context, sessionID, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	ch := make(chan cdpCallResult, 1)

	c.mu.Lock()
	if c.closedErr != nil {
		err := c.closedErr
		c.mu.Unlock()
		return nil, err
	}
	c.pending[id] = ch
	c.mu.Unlock()

	payload := map[string]any{
		"id":     id,
		"method": method,
	}
	if sessionID != "" {
		payload["sessionId"] = sessionID
	}
	if params != nil {
		payload["params"] = params
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		c.removePending(id)
		return nil, err
	}

	c.writeMu.Lock()
	writeErr := c.conn.Write(ctx, websocket.MessageText, raw)
	c.writeMu.Unlock()
	if writeErr != nil {
		c.removePending(id)
		return nil, writeErr
	}

	select {
	case res := <-ch:
		return res.result, res.err
	case <-ctx.Done():
		c.removePending(id)
		return nil, ctx.Err()
	}
}

func (c *cdpClient) closedError() error {
	c.mu.Lock()
	err := c.closedErr
	c.mu.Unlock()
	if err != nil {
		return err
	}
	return errors.New("cdp connection closed")
}

func (c *cdpClient) removePending(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *cdpClient) close() {
	c.cancel()
	_ = c.conn.Close(websocket.StatusNormalClosure, "")
	<-c.done
}
