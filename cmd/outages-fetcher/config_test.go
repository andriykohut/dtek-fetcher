package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestLoadConfig_Defaults(t *testing.T) {
	cfg, err := loadConfig(func(string) string { return "" })
	if err != nil {
		t.Fatalf("loadConfig defaults: %v", err)
	}
	if cfg.DataDir != "/data" {
		t.Fatalf("DataDir=%q", cfg.DataDir)
	}
	if cfg.ListenAddr != ":8080" {
		t.Fatalf("ListenAddr=%q", cfg.ListenAddr)
	}
	if cfg.PollInterval != 5*time.Minute {
		t.Fatalf("PollInterval=%v", cfg.PollInterval)
	}
	if cfg.FetchTimeout != 60*time.Second {
		t.Fatalf("FetchTimeout=%v", cfg.FetchTimeout)
	}
	if len(cfg.Regions) != 2 {
		t.Fatalf("expected 2 regions, got %d", len(cfg.Regions))
	}
	if cfg.Regions[0].Name != "odesa" || len(cfg.Regions[0].Fetchers) != 2 ||
		cfg.Regions[0].Fetchers[0].Name() != "http" || cfg.Regions[0].Fetchers[1].Name() != "lightpanda" {
		t.Fatalf("unexpected odesa config: %+v", cfg.Regions[0])
	}
	if cfg.Regions[1].Name != "kyiv-region" || len(cfg.Regions[1].Fetchers) != 1 ||
		cfg.Regions[1].Fetchers[0].Name() != "lightpanda" {
		t.Fatalf("unexpected kyiv-region config: %+v", cfg.Regions[1])
	}
}

func TestLoadConfig_CustomStrategiesAndDisableRegion(t *testing.T) {
	env := map[string]string{
		"ODESA_STRATEGIES":       "http,lightpanda,chrome",
		"KYIV_REGION_STRATEGIES": "off",
		"POLL_INTERVAL":          "3m",
		"FETCH_TIMEOUT":          "45s",
	}
	cfg, err := loadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("loadConfig custom: %v", err)
	}
	if len(cfg.Regions) != 1 {
		t.Fatalf("expected 1 enabled region, got %d", len(cfg.Regions))
	}
	r := cfg.Regions[0]
	if r.Name != "odesa" || len(r.Fetchers) != 3 {
		t.Fatalf("unexpected region: %+v", r)
	}
	if r.Fetchers[0].Name() != "http" || r.Fetchers[1].Name() != "lightpanda" || r.Fetchers[2].Name() != "chrome" {
		t.Fatalf("unexpected strategy order: %s, %s, %s", r.Fetchers[0].Name(), r.Fetchers[1].Name(), r.Fetchers[2].Name())
	}
}

func TestLoadConfig_RejectsUnknownStrategy(t *testing.T) {
	_, err := loadConfig(func(k string) string {
		if k == "ODESA_STRATEGIES" {
			return "flaresolverr"
		}
		return ""
	})
	if err == nil {
		t.Fatalf("expected error for unknown strategy")
	}
}

func TestLoadConfig_ZhytomyrIsReadTwice(t *testing.T) {
	var agent string
	site := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { agent = r.UserAgent() }))
	defer site.Close()
	env := map[string]string{
		"ZHYTOMYR_STRATEGIES": "lightpanda,chrome",
		"ZHYTOMYR_URL":        site.URL,
		"USER_AGENT":          "outages-fetcher/0.1",
	}
	cfg, err := loadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Regions) != 3 {
		t.Fatalf("%d regions", len(cfg.Regions))
	}
	r := cfg.Regions[2]
	if r.Name != "zhytomyr" || r.File != "zhytomyr.json" || r.URL != site.URL || len(r.Fetchers) != 2 {
		t.Fatalf("unexpected region: %+v", r)
	}
	if _, err := r.Parse(`<h3>Графіки погодинних відключень не діють</h3>`, time.Now()); err != nil {
		t.Fatalf("not the parser of Zhytomyr's page: %v", err)
	}
	if _, err := r.Confirm.Fetch(context.Background(), r.URL); err != nil {
		t.Fatal(err)
	}
	if agent != "dtek-fetcher/0.1" {
		t.Fatalf("confirmed as %q", agent)
	}
}

func TestLoadConfig_ZhytomyrNeedsABrowser(t *testing.T) {
	for _, strategies := range []string{"http", "lightpanda,http"} {
		_, err := loadConfig(func(k string) string {
			if k == "ZHYTOMYR_STRATEGIES" {
				return strategies
			}
			return ""
		})
		if err == nil {
			t.Fatalf("accepted %q", strategies)
		}
	}
}

func TestLoadConfig_KyivLightpandaPersistsCookiesIndependently(t *testing.T) {
	var (
		mu              sync.Mutex
		getCookiesCount int
		setCookiesCalls [][]map[string]any
	)
	cdpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			writeJSON := func(v any) {
				b, _ := json.Marshal(v)
				_ = c.Write(r.Context(), websocket.MessageText, b)
			}
			switch req.Method {
			case "Target.createBrowserContext":
				writeJSON(map[string]any{"id": req.ID, "result": map[string]any{"browserContextId": "ctx-1"}})
			case "Target.createTarget":
				writeJSON(map[string]any{"id": req.ID, "result": map[string]any{"targetId": "tgt-1"}})
			case "Target.attachToTarget":
				writeJSON(map[string]any{"id": req.ID, "result": map[string]any{"sessionId": "sess-1"}})
			case "Page.navigate":
				writeJSON(map[string]any{"id": req.ID, "sessionId": req.SessionID, "result": map[string]any{"frameId": "f-1"}})
				writeJSON(map[string]any{"method": "Page.loadEventFired", "sessionId": req.SessionID, "params": map[string]any{"timestamp": 1.0}})
			case "Runtime.evaluate":
				writeJSON(map[string]any{
					"id":        req.ID,
					"sessionId": req.SessionID,
					"result":    map[string]any{"result": map[string]any{"type": "string", "value": `<html><script>DisconSchedule.fact = {};</script></html>`}},
				})
			case "Network.getCookies":
				mu.Lock()
				getCookiesCount++
				mu.Unlock()
				writeJSON(map[string]any{
					"id":        req.ID,
					"sessionId": req.SessionID,
					"result": map[string]any{
						"cookies": []map[string]any{
							{"name": "incap_ses", "value": "abc", "domain": ".dtek-krem.com.ua", "path": "/", "session": true},
						},
					},
				})
			case "Network.setCookies":
				var params struct {
					Cookies []map[string]any `json:"cookies"`
				}
				_ = json.Unmarshal(req.Params, &params)
				mu.Lock()
				setCookiesCalls = append(setCookiesCalls, params.Cookies)
				mu.Unlock()
				writeJSON(map[string]any{"id": req.ID, "sessionId": req.SessionID, "result": map[string]any{}})
			default:
				writeJSON(map[string]any{"id": req.ID, "sessionId": req.SessionID, "result": map[string]any{}})
			}
		}
	}))
	defer cdpSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(cdpSrv.URL, "http")
	cfg, err := loadConfig(func(k string) string {
		switch k {
		case "LIGHTPANDA_CDP_URL":
			return wsURL
		case "CDP_SETTLE_TIMEOUT":
			return "50ms"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	odesaLP := cfg.Regions[0].Fetchers[1]
	kyivLP := cfg.Regions[1].Fetchers[0]
	if odesaLP == kyivLP {
		t.Fatalf("expected kyiv-region and odesa to use distinct lightpanda fetchers")
	}

	if _, err := kyivLP.Fetch(context.Background(), cfg.Regions[1].URL); err != nil {
		t.Fatalf("kyiv Fetch 1: %v", err)
	}
	kyivLP.(interface{ CommitSession() }).CommitSession()
	if _, err := kyivLP.Fetch(context.Background(), cfg.Regions[1].URL); err != nil {
		t.Fatalf("kyiv Fetch 2: %v", err)
	}

	mu.Lock()
	gotSetCalls := len(setCookiesCalls)
	gotCookieName := ""
	gotCookieVal := ""
	if gotSetCalls == 1 && len(setCookiesCalls[0]) == 1 {
		gotCookieName, _ = setCookiesCalls[0][0]["name"].(string)
		gotCookieVal, _ = setCookiesCalls[0][0]["value"].(string)
	}
	getCountBeforeOdesa := getCookiesCount
	mu.Unlock()

	if gotSetCalls != 1 || gotCookieName != "incap_ses" || gotCookieVal != "abc" {
		t.Fatalf("expected kyiv Fetch 2 to inject incap_ses=abc, got calls=%v", setCookiesCalls)
	}

	// Odesa's lightpanda fetcher must stay completely stateless (no get/set cookies).
	if _, err := odesaLP.Fetch(context.Background(), cfg.Regions[0].URL); err != nil {
		t.Fatalf("odesa Fetch: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if getCookiesCount != getCountBeforeOdesa || len(setCookiesCalls) != 1 {
		t.Fatalf("odesa lightpanda touched cookies: get before=%d after=%d, setCalls=%d",
			getCountBeforeOdesa, getCookiesCount, len(setCookiesCalls))
	}
}
