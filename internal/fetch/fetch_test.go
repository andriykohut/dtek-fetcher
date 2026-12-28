package fetch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andriykohut/outages-fetcher/internal/parse"
	"github.com/coder/websocket"
)

func TestHTTPFetcher_SuccessAndErrors(t *testing.T) {
	var gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html><body>hello</body></html>"))
		case "/fail":
			w.WriteHeader(http.StatusBadGateway)
		case "/huge":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(strings.Repeat("a", 1024)))
		}
	}))
	defer srv.Close()

	f := NewHTTP("custom-ua/1.0", 512)
	body, err := f.Fetch(context.Background(), srv.URL+"/ok")
	if err != nil {
		t.Fatalf("Fetch /ok: %v", err)
	}
	if body != "<html><body>hello</body></html>" {
		t.Fatalf("unexpected body: %q", body)
	}
	if gotUA != "custom-ua/1.0" {
		t.Fatalf("unexpected User-Agent: %q", gotUA)
	}

	if _, err := f.Fetch(context.Background(), srv.URL+"/fail"); err == nil {
		t.Fatalf("expected error on 502")
	}
	if _, err := f.Fetch(context.Background(), srv.URL+"/huge"); err == nil {
		t.Fatalf("expected error on oversized body")
	}
}

func TestHTTPFetcher_KeepsCookiesWithinOneFetchOnly(t *testing.T) {
	var withCookie []bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := r.Cookie("visit")
		withCookie = append(withCookie, err == nil)
		if err != nil {
			http.SetCookie(w, &http.Cookie{Name: "visit", Value: "1", Path: "/"})
			http.Redirect(w, r, r.URL.Path, http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("page"))
	}))
	defer srv.Close()

	f := NewHTTP("", 0)
	for i := range 2 {
		body, err := f.Fetch(context.Background(), srv.URL+"/shutdowns")
		if err != nil || body != "page" {
			t.Fatalf("Fetch %d: got %q, %v", i+1, body, err)
		}
	}
	if want := []bool{false, true, false, true}; !slices.Equal(withCookie, want) {
		t.Fatalf("requests with a cookie: got %v, want %v", withCookie, want)
	}
}

func TestHTTPFetcher_Unchanged(t *testing.T) {
	const pageHTML = `<html><head><meta name="csrf-token" content="a&amp;b=="><meta name="ajaxUrl" content="/ua/ajax"></head></html>`
	cases := []struct {
		name     string
		status   int
		answer   string
		want     bool
		wantErr  bool
		botCheck bool
	}{
		{name: "same schedule", status: 200, answer: `{"result":false}`, want: true},
		{name: "new schedule", status: 200, answer: `{"result":true,"fact":{"update":"26.12.2026 09:00"}}`},
		{name: "false with an explanation", status: 200, answer: `{"result":false,"text":"error"}`},
		{name: "expired session", status: 400, answer: `Bad Request (#400)`, wantErr: true},
		{name: "check page", status: 200, answer: `<html><script src="/_Incapsula_Resource"></script></html>`, wantErr: true, botCheck: true},
		{name: "answer that is not JSON", status: 200, answer: `<html>error</html>`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/ua/shutdowns" {
					http.SetCookie(w, &http.Cookie{Name: "session", Value: "s1", Path: "/"})
					_, _ = w.Write([]byte(pageHTML))
					return
				}
				cookie, _ := r.Cookie("session")
				if r.Method != http.MethodPost || r.URL.Path != "/ua/ajax" ||
					cookie == nil || cookie.Value != "s1" ||
					r.Header.Get("X-CSRF-Token") != "a&b==" ||
					r.Header.Get("X-Requested-With") != "XMLHttpRequest" ||
					r.Header.Get("User-Agent") != "custom-ua/1.0" ||
					r.PostFormValue("method") != "checkDisconUpdate" ||
					r.PostFormValue("update") != "26.12.2026 07:38" {
					t.Errorf("unexpected check: %s %s, headers %v, form %v", r.Method, r.URL, r.Header, r.PostForm)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.answer))
			}))
			defer srv.Close()

			f := NewHTTP("custom-ua/1.0", 0)
			pageURL := srv.URL + "/ua/shutdowns"
			if _, err := f.Fetch(context.Background(), pageURL); err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			got, err := f.Unchanged(context.Background(), pageURL, "26.12.2026 07:38")
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("Unchanged: got %v, %v; want %v, error %v", got, err, tc.want, tc.wantErr)
			}
			if errors.Is(err, parse.ErrBotCheck) != tc.botCheck {
				t.Fatalf("Unchanged: got error %v, want the bot check %v", err, tc.botCheck)
			}
		})
	}
}

func TestHTTPFetcher_UnchangedNeedsTheSessionOfAPage(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		_, _ = w.Write([]byte(`<html>no token</html>`))
	}))
	defer srv.Close()

	f := NewHTTP("", 0)
	if _, err := f.Unchanged(context.Background(), srv.URL, "26.12.2026 07:38"); err == nil {
		t.Fatalf("expected an error before any Fetch")
	}
	if _, err := f.Fetch(context.Background(), srv.URL); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if _, err := f.Unchanged(context.Background(), srv.URL, "26.12.2026 07:38"); err == nil {
		t.Fatalf("expected an error after a page without a token")
	}
	if requests != 1 {
		t.Fatalf("got %d requests, want only the one of Fetch", requests)
	}
}

type mockCDPState struct {
	mu                 sync.Mutex
	methods            []string
	rejectBlockedURLs  bool
	blockedURLs        string
	versionHosts       []string
	rejectCreateCtx    bool
	hangNavigate       bool
	html               string
	htmlSequence       []string
	readyStates        []string
	evalCount          int
	closedTarget       bool
	disposedContext    bool
	calledBrowserClose bool
	disposeOnDetach    bool

	cookiesToReturn   []map[string]any
	rawGetCookiesResp json.RawMessage
	rejectSetCookies  bool
	rejectSetCookie   bool
	setCookieFalse    bool
	rejectGetCookies  bool
	setCookiesCalls   [][]map[string]any
	setCookieCalls    []map[string]any
	getCookiesCalls   []json.RawMessage
}

func startMockCDPServer(t *testing.T, st *mockCDPState) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			st.mu.Lock()
			st.versionHosts = append(st.versionHosts, r.Host)
			st.mu.Unlock()
			u, _ := url.Parse(srv.URL)
			// Deliberately return hostname "chrome" in webSocketDebuggerUrl to verify client rewrites to resolved IP.
			wsURL := fmt.Sprintf("ws://chrome:%s/devtools/browser/test-id", u.Port())
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"webSocketDebuggerUrl": wsURL})
			return
		}

		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer c.CloseNow()

		for {
			_, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			var req struct {
				ID        int64           `json:"id"`
				SessionID string          `json:"sessionId"`
				Method    string          `json:"method"`
				Params    json.RawMessage `json:"params"`
			}
			if err := json.Unmarshal(data, &req); err != nil {
				return
			}

			st.mu.Lock()
			st.methods = append(st.methods, req.Method)
			if req.Method == "Browser.close" {
				st.calledBrowserClose = true
			}
			rejectCtx := st.rejectCreateCtx
			hangNav := st.hangNavigate
			st.mu.Unlock()

			writeJSON := func(v any) {
				b, _ := json.Marshal(v)
				_ = c.Write(r.Context(), websocket.MessageText, b)
			}

			switch req.Method {
			case "Target.createBrowserContext":
				var params struct {
					DisposeOnDetach bool `json:"disposeOnDetach"`
				}
				_ = json.Unmarshal(req.Params, &params)
				st.mu.Lock()
				st.disposeOnDetach = params.DisposeOnDetach
				st.mu.Unlock()
				if rejectCtx {
					writeJSON(map[string]any{"id": req.ID, "error": map[string]any{"code": -32601, "message": "not found"}})
				} else {
					writeJSON(map[string]any{"id": req.ID, "result": map[string]any{"browserContextId": "ctx-1"}})
				}
			case "Target.createTarget":
				writeJSON(map[string]any{"id": req.ID, "result": map[string]any{"targetId": "tgt-1"}})
			case "Target.attachToTarget":
				writeJSON(map[string]any{"id": req.ID, "result": map[string]any{"sessionId": "sess-1"}})
			case "Page.enable":
				writeJSON(map[string]any{"id": req.ID, "sessionId": req.SessionID, "result": map[string]any{}})
			case "Network.setBlockedURLs":
				st.mu.Lock()
				st.blockedURLs = string(req.Params)
				reject := st.rejectBlockedURLs
				st.mu.Unlock()
				if reject {
					writeJSON(map[string]any{"id": req.ID, "sessionId": req.SessionID, "error": map[string]any{"code": -32601, "message": "not found"}})
				} else {
					writeJSON(map[string]any{"id": req.ID, "sessionId": req.SessionID, "result": map[string]any{}})
				}
			case "Network.setCookies":
				var params struct {
					Cookies []map[string]any `json:"cookies"`
				}
				_ = json.Unmarshal(req.Params, &params)
				st.mu.Lock()
				st.setCookiesCalls = append(st.setCookiesCalls, params.Cookies)
				reject := st.rejectSetCookies
				st.mu.Unlock()
				if reject {
					writeJSON(map[string]any{"id": req.ID, "sessionId": req.SessionID, "error": map[string]any{"code": -32601, "message": "not found"}})
				} else {
					writeJSON(map[string]any{"id": req.ID, "sessionId": req.SessionID, "result": map[string]any{}})
				}
			case "Network.setCookie":
				var params map[string]any
				_ = json.Unmarshal(req.Params, &params)
				st.mu.Lock()
				st.setCookieCalls = append(st.setCookieCalls, params)
				reject := st.rejectSetCookie
				retFalse := st.setCookieFalse
				st.mu.Unlock()
				if reject {
					writeJSON(map[string]any{"id": req.ID, "sessionId": req.SessionID, "error": map[string]any{"code": -32601, "message": "not found"}})
				} else {
					writeJSON(map[string]any{"id": req.ID, "sessionId": req.SessionID, "result": map[string]any{"success": !retFalse}})
				}
			case "Network.getCookies":
				st.mu.Lock()
				st.getCookiesCalls = append(st.getCookiesCalls, req.Params)
				reject := st.rejectGetCookies
				rawResp := st.rawGetCookiesResp
				cookies := st.cookiesToReturn
				st.mu.Unlock()
				if reject {
					writeJSON(map[string]any{"id": req.ID, "sessionId": req.SessionID, "error": map[string]any{"code": -32601, "message": "not found"}})
				} else if len(rawResp) > 0 {
					writeJSON(map[string]any{"id": req.ID, "sessionId": req.SessionID, "result": rawResp})
				} else {
					if cookies == nil {
						cookies = []map[string]any{}
					}
					writeJSON(map[string]any{"id": req.ID, "sessionId": req.SessionID, "result": map[string]any{"cookies": cookies}})
				}
			case "Page.navigate":
				writeJSON(map[string]any{"id": req.ID, "sessionId": req.SessionID, "result": map[string]any{"frameId": "f-1"}})
				if !hangNav {
					writeJSON(map[string]any{"method": "Page.loadEventFired", "sessionId": req.SessionID, "params": map[string]any{"timestamp": 1.0}})
				}
			case "Runtime.evaluate":
				var evalParams struct {
					Expression string `json:"expression"`
				}
				_ = json.Unmarshal(req.Params, &evalParams)
				st.mu.Lock()
				respHTML := st.html
				if len(st.htmlSequence) > 0 {
					idx := st.evalCount
					if idx >= len(st.htmlSequence) {
						idx = len(st.htmlSequence) - 1
					}
					respHTML = st.htmlSequence[idx]
				}
				if len(st.readyStates) > 0 {
					idx := st.evalCount
					if idx >= len(st.readyStates) {
						idx = len(st.readyStates) - 1
					}
					if st.readyStates[idx] == "loading" && strings.Contains(evalParams.Expression, "document.readyState") {
						respHTML = ""
					}
				}
				st.evalCount++
				st.mu.Unlock()
				writeJSON(map[string]any{
					"id":        req.ID,
					"sessionId": req.SessionID,
					"result": map[string]any{
						"result": map[string]any{"type": "string", "value": respHTML},
					},
				})
			case "Target.closeTarget":
				st.mu.Lock()
				st.closedTarget = true
				st.mu.Unlock()
				writeJSON(map[string]any{"id": req.ID, "result": map[string]any{"success": true}})
			case "Target.disposeBrowserContext":
				st.mu.Lock()
				st.disposedContext = true
				st.mu.Unlock()
				writeJSON(map[string]any{"id": req.ID, "result": map[string]any{}})
			default:
				writeJSON(map[string]any{"id": req.ID, "result": map[string]any{}})
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestCDPFetcher_ChromeDiscoveryResolvesHostToIPAndCleansUp(t *testing.T) {
	st := &mockCDPState{html: `<html><script>DisconSchedule.fact = {};</script></html>`}
	srv := startMockCDPServer(t, st)
	u, _ := url.Parse(srv.URL)

	f := NewCDP("chrome", fmt.Sprintf("http://chrome:%s", u.Port()), CDPOptions{
		ResolveIP: func(_ context.Context, host string) (net.IP, error) {
			if host != "chrome" {
				t.Errorf("expected resolver called with chrome, got %q", host)
			}
			return net.ParseIP("127.0.0.1"), nil
		},
		SettleTimeout: 500 * time.Millisecond,
	})

	html, err := f.Fetch(context.Background(), "https://example.test/shutdowns")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if html != st.html {
		t.Fatalf("got %q, want %q", html, st.html)
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.versionHosts) != 1 || !strings.HasPrefix(st.versionHosts[0], "127.0.0.1:") {
		t.Fatalf("expected /json/version Host to be resolved IP, got %v", st.versionHosts)
	}
	if !st.closedTarget || !st.disposedContext {
		t.Fatalf("expected target closed (%v) and context disposed (%v)", st.closedTarget, st.disposedContext)
	}
	if st.calledBrowserClose {
		t.Fatalf("must NEVER call Browser.close on shared browser")
	}
	if !st.disposeOnDetach {
		t.Fatalf("the browser must drop the context by itself when the connection ends without cleanup")
	}
}

func TestCDPFetcher_DirectWSLightpandaFallbackContext(t *testing.T) {
	st := &mockCDPState{
		rejectCreateCtx: true,
		html:            `<html><script>DisconSchedule.fact = {};</script></html>`,
	}
	srv := startMockCDPServer(t, st)
	u, _ := url.Parse(srv.URL)

	f := NewCDP("lightpanda", fmt.Sprintf("ws://lightpanda:%s", u.Port()), CDPOptions{
		ResolveIP: func(_ context.Context, _ string) (net.IP, error) {
			return net.ParseIP("127.0.0.1"), nil
		},
		SettleTimeout: 500 * time.Millisecond,
	})

	html, err := f.Fetch(context.Background(), "https://example.test/shutdowns")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if html != st.html {
		t.Fatalf("got %q, want %q", html, st.html)
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.closedTarget {
		t.Fatalf("expected Target.closeTarget called")
	}
	if st.disposedContext {
		t.Fatalf("should not call disposeBrowserContext when createBrowserContext was unsupported")
	}
}

func TestCDPFetcher_BlocksScriptsBeforeNavigating(t *testing.T) {
	for _, reject := range []bool{false, true} {
		t.Run(fmt.Sprintf("rejected=%v", reject), func(t *testing.T) {
			st := &mockCDPState{
				rejectBlockedURLs: reject,
				html:              `<html><script>DisconSchedule.fact = {};</script></html>`,
			}
			srv := startMockCDPServer(t, st)
			u, _ := url.Parse(srv.URL)
			f := NewCDP("lightpanda", fmt.Sprintf("ws://127.0.0.1:%s", u.Port()), CDPOptions{SettleTimeout: 50 * time.Millisecond})

			html, err := f.Fetch(context.Background(), "https://example.test/shutdowns")
			if err != nil || html != st.html {
				t.Fatalf("Fetch: got %q, %v", html, err)
			}

			st.mu.Lock()
			defer st.mu.Unlock()
			block, navigate := slices.Index(st.methods, "Network.setBlockedURLs"), slices.Index(st.methods, "Page.navigate")
			if block < 0 || block > navigate {
				t.Fatalf("expected Network.setBlockedURLs before Page.navigate, got %v", st.methods)
			}
			if !strings.Contains(st.blockedURLs, `{"block":true,"urlPattern":"*://*/dist/js/*"}`) {
				t.Fatalf("unexpected parameters: %s", st.blockedURLs)
			}
		})
	}
}

func TestCDPFetcher_RejectsOversizedPage(t *testing.T) {
	page := `<html><script>DisconSchedule.fact = {};</script>`
	st := &mockCDPState{html: page + strings.Repeat("a", DefaultMaxHTMLBytes+1-len(page))}
	srv := startMockCDPServer(t, st)
	u, _ := url.Parse(srv.URL)

	f := NewCDP("chrome", fmt.Sprintf("ws://127.0.0.1:%s", u.Port()), CDPOptions{SettleTimeout: 50 * time.Millisecond})

	if _, err := f.Fetch(context.Background(), "https://example.test/huge"); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("expected a size limit error, got %v", err)
	}
}

func TestCDPFetcher_CleansUpTargetAndContextOnTimeout(t *testing.T) {
	st := &mockCDPState{hangNavigate: true}
	srv := startMockCDPServer(t, st)
	u, _ := url.Parse(srv.URL)

	f := NewCDP("chrome", fmt.Sprintf("ws://127.0.0.1:%s", u.Port()), CDPOptions{
		SettleTimeout: 200 * time.Millisecond,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	if _, err := f.Fetch(ctx, "https://example.test/slow"); err == nil {
		t.Fatalf("expected timeout error")
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.closedTarget || !st.disposedContext {
		t.Fatalf("expected cleanup on timeout: closedTarget=%v disposedContext=%v", st.closedTarget, st.disposedContext)
	}
}

func TestCDPFetcher_ReturnsScheduleWithoutLoadEvent(t *testing.T) {
	want := `<html><body><script>DisconSchedule.fact = {"update":"26.12.2026 07:38"};</script></body></html>`
	st := &mockCDPState{
		hangNavigate: true, // Page.loadEventFired never arrives (e.g. stuck tracker/image)
		htmlSequence: []string{
			`<html><head></head><body></body></html>`,
			want,
		},
	}
	srv := startMockCDPServer(t, st)
	u, _ := url.Parse(srv.URL)

	f := NewCDP("chrome", fmt.Sprintf("ws://127.0.0.1:%s", u.Port()), CDPOptions{
		SettleTimeout: 500 * time.Millisecond,
		PollInterval:  20 * time.Millisecond,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	start := time.Now()
	got, err := f.Fetch(ctx, "https://example.test/stuck-tracker")
	if err != nil {
		t.Fatalf("Fetch should succeed without Page.loadEventFired: %v", err)
	}
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("Fetch took too long: %v", time.Since(start))
	}
}

func TestCDPFetcher_WaitsForCompleteFactObject(t *testing.T) {
	want := `<html><body><script>DisconSchedule.fact = {"update":"26.12.2026 07:38"};</script></body></html>`
	st := &mockCDPState{
		hangNavigate: true,
		htmlSequence: []string{
			`<html><body><script>DisconSchedule.fact = {"update":"26.12.2026`,
			want,
		},
	}
	srv := startMockCDPServer(t, st)
	u, _ := url.Parse(srv.URL)

	f := NewCDP("chrome", fmt.Sprintf("ws://127.0.0.1:%s", u.Port()), CDPOptions{
		SettleTimeout: 500 * time.Millisecond,
		PollInterval:  20 * time.Millisecond,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	got, err := f.Fetch(ctx, "https://example.test/streaming")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if got != want {
		t.Fatalf("expected complete HTML after partial poll, got %q", got)
	}
}

func TestCDPFetcher_CheckPageStopsAfterLoadAndSettle(t *testing.T) {
	checkHTML := `<html><head><script src="/_Incapsula"></script></head><body></body></html>`
	st := &mockCDPState{
		html: checkHTML,
	}
	srv := startMockCDPServer(t, st)
	u, _ := url.Parse(srv.URL)

	f := NewCDP("chrome", fmt.Sprintf("ws://127.0.0.1:%s", u.Port()), CDPOptions{
		SettleTimeout: 80 * time.Millisecond,
		PollInterval:  20 * time.Millisecond,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	start := time.Now()
	got, err := f.Fetch(ctx, "https://example.test/check")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if got != checkHTML {
		t.Fatalf("got %q, want %q", got, checkHTML)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("check page waited too long (%v); should stop after load + settle", elapsed)
	}
}

func TestCDPFetcher_HungAboutBlankTimesOutWithError(t *testing.T) {
	st := &mockCDPState{
		hangNavigate: true,
		html:         `<html><head></head><body></body></html>`,
	}
	srv := startMockCDPServer(t, st)
	u, _ := url.Parse(srv.URL)

	f := NewCDP("chrome", fmt.Sprintf("ws://127.0.0.1:%s", u.Port()), CDPOptions{
		SettleTimeout: 200 * time.Millisecond,
		PollInterval:  20 * time.Millisecond,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	if _, err := f.Fetch(ctx, "https://example.test/hung"); err == nil {
		t.Fatalf("expected timeout error when navigation hangs on about:blank")
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.closedTarget || !st.disposedContext {
		t.Fatalf("expected cleanup on timeout: closedTarget=%v disposedContext=%v", st.closedTarget, st.disposedContext)
	}
}

func TestCDPFetcher_WaitsUntilDocumentReadyStateLeavesLoading(t *testing.T) {
	partialWithoutBanner := `<html><body><script>DisconSchedule.fact = {"update":"26.12.2026 07:38"};</script></body></html>`
	fullWithLateBanner := `<html><body><script>DisconSchedule.fact = {"update":"26.12.2026 07:38"};</script><div class="m-attention__text">Введені екстрені відключення.</div></body></html>`

	st := &mockCDPState{
		hangNavigate: true, // Page.loadEventFired never arrives (stuck image)
		readyStates:  []string{"loading", "interactive"},
		htmlSequence: []string{partialWithoutBanner, fullWithLateBanner},
	}
	srv := startMockCDPServer(t, st)
	u, _ := url.Parse(srv.URL)

	f := NewCDP("chrome", fmt.Sprintf("ws://127.0.0.1:%s", u.Port()), CDPOptions{
		SettleTimeout: 500 * time.Millisecond,
		PollInterval:  20 * time.Millisecond,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	got, err := f.Fetch(ctx, "https://example.test/late-banner")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if !strings.Contains(got, "Введені екстрені відключення.") {
		t.Fatalf("lost late emergency banner while document was still loading; got %q", got)
	}
}

func TestCDPFetcher_StatelessByDefaultDoesNotTouchCookies(t *testing.T) {
	st := &mockCDPState{
		html: `<html><script>DisconSchedule.fact = {};</script></html>`,
		cookiesToReturn: []map[string]any{
			{"name": "incap_ses", "value": "v1", "domain": ".dtek-krem.com.ua", "path": "/", "session": true, "expires": -1},
		},
	}
	srv := startMockCDPServer(t, st)
	u, _ := url.Parse(srv.URL)

	f := NewCDP("lightpanda", fmt.Sprintf("ws://127.0.0.1:%s", u.Port()), CDPOptions{SettleTimeout: 50 * time.Millisecond})
	if _, err := f.Fetch(context.Background(), "https://www.dtek-krem.com.ua/ua/shutdowns"); err != nil {
		t.Fatalf("Fetch 1: %v", err)
	}
	f.CommitSession()
	if _, err := f.Fetch(context.Background(), "https://www.dtek-krem.com.ua/ua/shutdowns"); err != nil {
		t.Fatalf("Fetch 2: %v", err)
	}
	f.ResetSession()

	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.getCookiesCalls) != 0 || len(st.setCookiesCalls) != 0 || len(st.setCookieCalls) != 0 {
		t.Fatalf("stateless fetcher touched cookies: get=%d setCookies=%d setCookie=%d",
			len(st.getCookiesCalls), len(st.setCookiesCalls), len(st.setCookieCalls))
	}
}

func TestCDPFetcher_PersistsCookiesOnlyAfterCommitAndResets(t *testing.T) {
	now := time.Date(2026, 12, 28, 22, 0, 0, 0, time.UTC)
	st := &mockCDPState{
		html: `<html><script>DisconSchedule.fact = {};</script></html>`,
		cookiesToReturn: []map[string]any{
			{"name": "incap_ses", "value": "s1", "domain": ".dtek-krem.com.ua", "path": "/", "session": true, "expires": -1},
			{"name": "visid", "value": "v1", "domain": ".dtek-krem.com.ua", "path": "/", "expires": float64(now.Add(time.Hour).Unix())},
			{"name": "expired", "value": "old", "domain": ".dtek-krem.com.ua", "path": "/", "expires": float64(now.Add(-time.Second).Unix())},
		},
	}
	srv := startMockCDPServer(t, st)
	u, _ := url.Parse(srv.URL)

	f := NewCDP("lightpanda", fmt.Sprintf("ws://127.0.0.1:%s", u.Port()), CDPOptions{
		SettleTimeout:  50 * time.Millisecond,
		PersistCookies: true,
		Now:            func() time.Time { return now },
	})

	// Fetch 1 captures cookies into pending, but CommitSession is NOT called.
	if _, err := f.Fetch(context.Background(), "https://www.dtek-krem.com.ua/ua/shutdowns"); err != nil {
		t.Fatalf("Fetch 1: %v", err)
	}

	// Fetch 2 before CommitSession must inject zero cookies; then returns incap_ses_2 and commits.
	st.mu.Lock()
	st.cookiesToReturn = []map[string]any{
		{"name": "incap_ses_2", "value": "s2", "domain": ".dtek-krem.com.ua", "path": "/", "session": true, "expires": -1, "httpOnly": true, "secure": true},
	}
	st.mu.Unlock()
	if _, err := f.Fetch(context.Background(), "https://www.dtek-krem.com.ua/ua/shutdowns"); err != nil {
		t.Fatalf("Fetch 2: %v", err)
	}
	st.mu.Lock()
	if len(st.setCookiesCalls) != 0 {
		st.mu.Unlock()
		t.Fatalf("uncommitted cookies were injected on Fetch 2: %v", st.setCookiesCalls)
	}
	st.methods = nil
	st.mu.Unlock()

	f.CommitSession()

	// Fetch 3 must inject incap_ses_2 BEFORE Page.navigate.
	if _, err := f.Fetch(context.Background(), "https://www.dtek-krem.com.ua/ua/shutdowns"); err != nil {
		t.Fatalf("Fetch 3: %v", err)
	}
	st.mu.Lock()
	if len(st.setCookiesCalls) != 1 || len(st.setCookiesCalls[0]) != 1 || st.setCookiesCalls[0][0]["name"] != "incap_ses_2" {
		st.mu.Unlock()
		t.Fatalf("expected incap_ses_2 injected on Fetch 3, got %v", st.setCookiesCalls)
	}
	setIdx := slices.Index(st.methods, "Network.setCookies")
	navIdx := slices.Index(st.methods, "Page.navigate")
	if setIdx < 0 || setIdx > navIdx {
		st.mu.Unlock()
		t.Fatalf("expected Network.setCookies before Page.navigate, got %v", st.methods)
	}
	st.mu.Unlock()

	// ResetSession clears stored cookies; Fetch 4 injects nothing.
	f.ResetSession()
	if _, err := f.Fetch(context.Background(), "https://www.dtek-krem.com.ua/ua/shutdowns"); err != nil {
		t.Fatalf("Fetch 4: %v", err)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.setCookiesCalls) != 1 {
		t.Fatalf("expected no cookie injection after ResetSession, got %d total calls", len(st.setCookiesCalls))
	}
}

func TestCDPFetcher_PrunesExpiredCookiesAndNormalizesSameSite(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 22, 0, 0, 0, time.UTC)
	now := t0
	st := &mockCDPState{
		html: `<html><script>DisconSchedule.fact = {};</script></html>`,
		cookiesToReturn: []map[string]any{
			{"name": "ten_min", "value": "a", "domain": ".dtek-krem.com.ua", "path": "/", "expires": float64(t0.Add(10 * time.Minute).Unix()), "sameSite": "no_restriction", "secure": true},
			{"name": "already_expired", "value": "b", "domain": ".dtek-krem.com.ua", "path": "/", "expires": float64(t0.Add(-time.Second).Unix()), "sameSite": "lax"},
			{"name": "sess_cookie", "value": "c", "domain": ".dtek-krem.com.ua", "path": "/", "session": true, "expires": -1, "sameSite": "strict"},
			{"name": "weird_ss", "value": "d", "domain": ".dtek-krem.com.ua", "path": "/", "expires": float64(t0.Add(time.Hour).Unix()), "sameSite": "weird"},
		},
	}
	srv := startMockCDPServer(t, st)
	u, _ := url.Parse(srv.URL)

	f := NewCDP("lightpanda", fmt.Sprintf("ws://127.0.0.1:%s", u.Port()), CDPOptions{
		SettleTimeout:  50 * time.Millisecond,
		PersistCookies: true,
		Now:            func() time.Time { return now },
	})

	if _, err := f.Fetch(context.Background(), "https://www.dtek-krem.com.ua/ua/shutdowns"); err != nil {
		t.Fatalf("Fetch 1: %v", err)
	}
	f.CommitSession()

	// Fetch 2 at t0+5m: 3 cookies injected, with normalized sameSite and omitted expires for session cookie.
	now = t0.Add(5 * time.Minute)
	if _, err := f.Fetch(context.Background(), "https://www.dtek-krem.com.ua/ua/shutdowns"); err != nil {
		t.Fatalf("Fetch 2: %v", err)
	}
	st.mu.Lock()
	if len(st.setCookiesCalls) != 1 || len(st.setCookiesCalls[0]) != 3 {
		st.mu.Unlock()
		t.Fatalf("Fetch 2: expected 3 cookies injected, got %v", st.setCookiesCalls)
	}
	byName := map[string]map[string]any{}
	for _, c := range st.setCookiesCalls[0] {
		byName[c["name"].(string)] = c
	}
	st.mu.Unlock()

	if byName["ten_min"]["sameSite"] != "None" {
		t.Fatalf("ten_min sameSite = %v, want None", byName["ten_min"]["sameSite"])
	}
	if byName["sess_cookie"]["sameSite"] != "Strict" {
		t.Fatalf("sess_cookie sameSite = %v, want Strict", byName["sess_cookie"]["sameSite"])
	}
	if _, hasExpires := byName["sess_cookie"]["expires"]; hasExpires {
		t.Fatalf("session cookie should omit expires, got %v", byName["sess_cookie"])
	}
	if _, hasSS := byName["weird_ss"]["sameSite"]; hasSS {
		t.Fatalf("unknown sameSite should be omitted, got %v", byName["weird_ss"])
	}

	// Fetch 3 at exact expiry boundary t0+10m: ten_min must be pruned.
	now = t0.Add(10 * time.Minute)
	if _, err := f.Fetch(context.Background(), "https://www.dtek-krem.com.ua/ua/shutdowns"); err != nil {
		t.Fatalf("Fetch 3: %v", err)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.setCookiesCalls) != 2 || len(st.setCookiesCalls[1]) != 2 {
		t.Fatalf("Fetch 3: expected 2 cookies at t0+10m, got %v", st.setCookiesCalls)
	}
	for _, c := range st.setCookiesCalls[1] {
		if c["name"] == "ten_min" {
			t.Fatalf("ten_min should have been pruned at exact expiry boundary")
		}
	}
}

func TestCDPFetcher_FallsBackToSetCookieAndDegradesOnMethodErrors(t *testing.T) {
	t.Run("falls back to Network.setCookie", func(t *testing.T) {
		st := &mockCDPState{
			html:             `<html><script>DisconSchedule.fact = {};</script></html>`,
			rejectSetCookies: true,
			cookiesToReturn: []map[string]any{
				{"name": "c1", "value": "v1", "domain": ".dtek-krem.com.ua", "path": "/", "session": true},
				{"name": "c2", "value": "v2", "domain": ".dtek-krem.com.ua", "path": "/", "session": true},
			},
		}
		srv := startMockCDPServer(t, st)
		u, _ := url.Parse(srv.URL)
		f := NewCDP("lightpanda", fmt.Sprintf("ws://127.0.0.1:%s", u.Port()), CDPOptions{
			SettleTimeout:  50 * time.Millisecond,
			PersistCookies: true,
		})

		if _, err := f.Fetch(context.Background(), "https://www.dtek-krem.com.ua/ua/shutdowns"); err != nil {
			t.Fatalf("Fetch 1: %v", err)
		}
		f.CommitSession()
		if _, err := f.Fetch(context.Background(), "https://www.dtek-krem.com.ua/ua/shutdowns"); err != nil {
			t.Fatalf("Fetch 2: %v", err)
		}

		st.mu.Lock()
		defer st.mu.Unlock()
		if len(st.setCookieCalls) != 2 {
			t.Fatalf("expected 2 Network.setCookie fallback calls, got %d", len(st.setCookieCalls))
		}
	})

	t.Run("degrades gracefully when all cookie methods fail", func(t *testing.T) {
		st := &mockCDPState{
			html: `<html><script>DisconSchedule.fact = {};</script></html>`,
			cookiesToReturn: []map[string]any{
				{"name": "c1", "value": "v1", "domain": ".dtek-krem.com.ua", "path": "/", "session": true},
			},
		}
		srv := startMockCDPServer(t, st)
		u, _ := url.Parse(srv.URL)
		f := NewCDP("lightpanda", fmt.Sprintf("ws://127.0.0.1:%s", u.Port()), CDPOptions{
			SettleTimeout:  50 * time.Millisecond,
			PersistCookies: true,
		})

		if _, err := f.Fetch(context.Background(), "https://www.dtek-krem.com.ua/ua/shutdowns"); err != nil {
			t.Fatalf("Fetch 1: %v", err)
		}
		f.CommitSession()

		st.mu.Lock()
		st.rejectSetCookies = true
		st.rejectSetCookie = true
		st.rejectGetCookies = true
		st.mu.Unlock()

		got, err := f.Fetch(context.Background(), "https://www.dtek-krem.com.ua/ua/shutdowns")
		if err != nil || got != st.html {
			t.Fatalf("Fetch 2: got %q, %v", got, err)
		}
		st.mu.Lock()
		defer st.mu.Unlock()
		if len(st.setCookiesCalls) != 1 || len(st.setCookieCalls) != 1 {
			t.Fatalf("expected injection attempts on both setCookies (%d) and setCookie (%d)",
				len(st.setCookiesCalls), len(st.setCookieCalls))
		}
	})
}

func TestCDPFetcher_FailedGetCookiesPreservesPreviousCommittedCookies(t *testing.T) {
	st := &mockCDPState{
		html: `<html><script>DisconSchedule.fact = {};</script></html>`,
		cookiesToReturn: []map[string]any{
			{"name": "c1", "value": "v1", "domain": ".dtek-krem.com.ua", "path": "/", "session": true},
		},
	}
	srv := startMockCDPServer(t, st)
	u, _ := url.Parse(srv.URL)
	f := NewCDP("lightpanda", fmt.Sprintf("ws://127.0.0.1:%s", u.Port()), CDPOptions{
		SettleTimeout:  50 * time.Millisecond,
		PersistCookies: true,
	})

	if _, err := f.Fetch(context.Background(), "https://www.dtek-krem.com.ua/ua/shutdowns"); err != nil {
		t.Fatalf("Fetch 1: %v", err)
	}
	f.CommitSession()

	// Fetch 2: Network.getCookies fails with a CDP method error; CommitSession must keep c1.
	st.mu.Lock()
	st.rejectGetCookies = true
	st.mu.Unlock()
	if _, err := f.Fetch(context.Background(), "https://www.dtek-krem.com.ua/ua/shutdowns"); err != nil {
		t.Fatalf("Fetch 2: %v", err)
	}
	f.CommitSession()

	// Fetch 3 must still inject c1.
	if _, err := f.Fetch(context.Background(), "https://www.dtek-krem.com.ua/ua/shutdowns"); err != nil {
		t.Fatalf("Fetch 3: %v", err)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.setCookiesCalls) != 2 || len(st.setCookiesCalls[1]) != 1 || st.setCookiesCalls[1][0]["name"] != "c1" {
		t.Fatalf("expected c1 preserved on Fetch 3, got %v", st.setCookiesCalls)
	}
}

func TestCDPFetcher_CookieURLForEmptyAndHostOnlyDomain(t *testing.T) {
	st := &mockCDPState{
		html: `<html><script>DisconSchedule.fact = {};</script></html>`,
		cookiesToReturn: []map[string]any{
			{"name": "host_only", "value": "h1", "domain": "www.dtek-krem.com.ua", "path": "/ua", "session": true},
			{"name": "sub_domain", "value": "d1", "domain": ".dtek-krem.com.ua", "path": "/", "session": true},
			{"name": "empty_dom", "value": "e1", "domain": "", "path": "/", "session": true},
		},
	}
	srv := startMockCDPServer(t, st)
	u, _ := url.Parse(srv.URL)
	f := NewCDP("lightpanda", fmt.Sprintf("ws://127.0.0.1:%s", u.Port()), CDPOptions{
		SettleTimeout:  50 * time.Millisecond,
		PersistCookies: true,
	})

	targetURL := "https://www.dtek-krem.com.ua/ua/shutdowns"
	if _, err := f.Fetch(context.Background(), targetURL); err != nil {
		t.Fatalf("Fetch 1: %v", err)
	}
	f.CommitSession()
	if _, err := f.Fetch(context.Background(), targetURL); err != nil {
		t.Fatalf("Fetch 2: %v", err)
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.setCookiesCalls) != 1 || len(st.setCookiesCalls[0]) != 3 {
		t.Fatalf("expected 3 cookies injected, got %v", st.setCookiesCalls)
	}
	byName := map[string]map[string]any{}
	for _, c := range st.setCookiesCalls[0] {
		byName[c["name"].(string)] = c
	}

	if byName["host_only"]["url"] != "https://www.dtek-krem.com.ua" || byName["host_only"]["path"] != "/ua" {
		t.Fatalf("host_only should use url+path, got %v", byName["host_only"])
	}
	if _, hasDomain := byName["host_only"]["domain"]; hasDomain {
		t.Fatalf("host_only should omit domain to stay host-only, got %v", byName["host_only"])
	}
	if byName["sub_domain"]["domain"] != ".dtek-krem.com.ua" {
		t.Fatalf("sub_domain should keep domain, got %v", byName["sub_domain"])
	}
	if _, hasURL := byName["sub_domain"]["url"]; hasURL {
		t.Fatalf("sub_domain should omit url, got %v", byName["sub_domain"])
	}
	if byName["empty_dom"]["url"] != targetURL {
		t.Fatalf("empty_dom should fall back to targetURL, got %v", byName["empty_dom"])
	}
	if _, hasDomain := byName["empty_dom"]["domain"]; hasDomain {
		t.Fatalf("empty_dom should omit domain, got %v", byName["empty_dom"])
	}
}

func TestCDPFetcher_MalformedGetCookiesNullPreservesCommittedCookies(t *testing.T) {
	st := &mockCDPState{
		html: `<html><script>DisconSchedule.fact = {};</script></html>`,
		cookiesToReturn: []map[string]any{
			{"name": "c1", "value": "v1", "domain": ".dtek-krem.com.ua", "path": "/", "session": true},
		},
	}
	srv := startMockCDPServer(t, st)
	u, _ := url.Parse(srv.URL)
	f := NewCDP("lightpanda", fmt.Sprintf("ws://127.0.0.1:%s", u.Port()), CDPOptions{
		SettleTimeout:  50 * time.Millisecond,
		PersistCookies: true,
	})

	if _, err := f.Fetch(context.Background(), "https://www.dtek-krem.com.ua/ua/shutdowns"); err != nil {
		t.Fatalf("Fetch 1: %v", err)
	}
	f.CommitSession()

	// Missing "cookies" key ({}) must not wipe c1 on CommitSession.
	st.mu.Lock()
	st.rawGetCookiesResp = json.RawMessage(`{}`)
	st.mu.Unlock()
	if _, err := f.Fetch(context.Background(), "https://www.dtek-krem.com.ua/ua/shutdowns"); err != nil {
		t.Fatalf("Fetch 2: %v", err)
	}
	f.CommitSession()

	// Explicit empty list ({"cookies":[]}) legitimately clears c1 on CommitSession.
	st.mu.Lock()
	st.rawGetCookiesResp = json.RawMessage(`{"cookies":[]}`)
	st.mu.Unlock()
	if _, err := f.Fetch(context.Background(), "https://www.dtek-krem.com.ua/ua/shutdowns"); err != nil {
		t.Fatalf("Fetch 3: %v", err)
	}
	st.mu.Lock()
	if len(st.setCookiesCalls) != 2 || len(st.setCookiesCalls[1]) != 1 || st.setCookiesCalls[1][0]["name"] != "c1" {
		st.mu.Unlock()
		t.Fatalf("expected c1 preserved after {} response, got %v", st.setCookiesCalls)
	}
	st.mu.Unlock()

	f.CommitSession()
	if _, err := f.Fetch(context.Background(), "https://www.dtek-krem.com.ua/ua/shutdowns"); err != nil {
		t.Fatalf("Fetch 4: %v", err)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.setCookiesCalls) != 2 {
		t.Fatalf("expected explicit empty cookies list to clear jar, got %v", st.setCookiesCalls)
	}
}

func TestCDPFetcher_LogsCookieDegradationWithoutValues(t *testing.T) {
	const secretVal = "super-secret-cookie-value"
	st := &mockCDPState{
		html: `<html><script>DisconSchedule.fact = {};</script></html>`,
		cookiesToReturn: []map[string]any{
			{"name": "incap_ses", "value": secretVal, "domain": ".dtek-krem.com.ua", "path": "/", "session": true},
		},
	}
	srv := startMockCDPServer(t, st)
	u, _ := url.Parse(srv.URL)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f := NewCDP("lightpanda", fmt.Sprintf("ws://127.0.0.1:%s", u.Port()), CDPOptions{
		SettleTimeout:  50 * time.Millisecond,
		PersistCookies: true,
		Logger:         logger,
	})

	if _, err := f.Fetch(context.Background(), "https://www.dtek-krem.com.ua/ua/shutdowns"); err != nil {
		t.Fatalf("Fetch 1: %v", err)
	}
	f.CommitSession()

	st.mu.Lock()
	st.rejectSetCookies = true
	st.setCookieFalse = true
	st.rejectGetCookies = true
	st.mu.Unlock()

	if _, err := f.Fetch(context.Background(), "https://www.dtek-krem.com.ua/ua/shutdowns"); err != nil {
		t.Fatalf("Fetch 2: %v", err)
	}

	logs := logBuf.String()
	for _, want := range []string{"Network.setCookies", "Network.setCookie", "Network.getCookies"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("expected warning mentioning %q in logs:\n%s", want, logs)
		}
	}
	if strings.Contains(logs, secretVal) {
		t.Fatalf("cookie value leaked into logs:\n%s", logs)
	}
}
