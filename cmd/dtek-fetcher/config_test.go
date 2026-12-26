package main

import (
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
