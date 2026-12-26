package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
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
