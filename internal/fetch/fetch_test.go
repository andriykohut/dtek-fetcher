package fetch

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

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

type mockCDPState struct {
	mu                 sync.Mutex
	methods            []string
	versionHosts       []string
	rejectCreateCtx    bool
	hangNavigate       bool
	html               string
	closedTarget       bool
	disposedContext    bool
	calledBrowserClose bool
	disposeOnDetach    bool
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
			htmlResp := st.html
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
			case "Page.navigate":
				writeJSON(map[string]any{"id": req.ID, "sessionId": req.SessionID, "result": map[string]any{"frameId": "f-1"}})
				if !hangNav {
					writeJSON(map[string]any{"method": "Page.loadEventFired", "sessionId": req.SessionID, "params": map[string]any{"timestamp": 1.0}})
				}
			case "Runtime.evaluate":
				writeJSON(map[string]any{
					"id":        req.ID,
					"sessionId": req.SessionID,
					"result": map[string]any{
						"result": map[string]any{"type": "string", "value": htmlResp},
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
