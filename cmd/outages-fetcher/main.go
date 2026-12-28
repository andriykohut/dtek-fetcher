package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/andriykohut/outages-fetcher/internal/fetch"
	"github.com/andriykohut/outages-fetcher/internal/parse"
	"github.com/andriykohut/outages-fetcher/internal/scheduler"
	"github.com/andriykohut/outages-fetcher/internal/store"
	"github.com/andriykohut/outages-fetcher/internal/ztoe"
)

const (
	defaultDataDir          = "/data"
	defaultListenAddr       = ":8080"
	defaultPollInterval     = 5 * time.Minute
	defaultFetchTimeout     = 60 * time.Second
	defaultCDPSettle        = 5 * time.Second
	defaultOdesaURL         = "https://www.dtek-oem.com.ua/ua/shutdowns"
	defaultKyivRegionURL    = "https://www.dtek-krem.com.ua/ua/shutdowns"
	defaultZhytomyrURL      = "https://www.ztoe.com.ua/unhooking-search.php"
	defaultLightpandaURL    = "ws://lightpanda:9222"
	defaultChromeURL        = "http://chrome:9222"
	defaultUserAgent        = "outages-fetcher/0.1"
	httpShutdownGracePeriod = 5 * time.Second

	// zhytomyrUserAgent does not follow USER_AGENT: Zhytomyroblenergo's site gives names that begin with "outages" a
	// table with other hours (seen on 2026-12-26).
	zhytomyrUserAgent = "dtek-fetcher/0.1"
)

type config struct {
	DataDir      string
	ListenAddr   string
	PollInterval time.Duration
	FetchTimeout time.Duration
	LogLevel     slog.Level
	Logger       *slog.Logger
	Regions      []scheduler.RegionConfig
}

func loadConfig(getenv func(string) string) (config, error) {
	strOr := func(key, def string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
		return def
	}
	durOr := func(key string, def time.Duration) (time.Duration, error) {
		raw := strings.TrimSpace(getenv(key))
		if raw == "" {
			return def, nil
		}
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return 0, fmt.Errorf("invalid %s=%q", key, raw)
		}
		return d, nil
	}

	pollInterval, err := durOr("POLL_INTERVAL", defaultPollInterval)
	if err != nil {
		return config{}, err
	}
	fetchTimeout, err := durOr("FETCH_TIMEOUT", defaultFetchTimeout)
	if err != nil {
		return config{}, err
	}
	cdpSettle, err := durOr("CDP_SETTLE_TIMEOUT", defaultCDPSettle)
	if err != nil {
		return config{}, err
	}

	level, err := parseLogLevel(strOr("LOG_LEVEL", "info"))
	if err != nil {
		return config{}, err
	}
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level}))

	lightpandaURL := strOr("LIGHTPANDA_CDP_URL", defaultLightpandaURL)
	registry := map[string]fetch.Fetcher{
		"http": fetch.NewHTTP(strOr("USER_AGENT", defaultUserAgent), fetch.DefaultMaxHTMLBytes),
		"lightpanda": fetch.NewCDP("lightpanda", lightpandaURL, fetch.CDPOptions{
			SettleTimeout: cdpSettle,
			Logger:        logger,
		}),
		"chrome": fetch.NewCDP("chrome", strOr("CHROME_CDP_URL", defaultChromeURL), fetch.CDPOptions{
			SettleTimeout: cdpSettle,
			Logger:        logger,
		}),
	}

	type regionSpec struct {
		name          string
		file          string
		urlKey        string
		defaultURL    string
		stratKey      string
		defaultStrats string
		parse         func(page string, readAt time.Time) (parse.Result, error)
		confirm       fetch.Fetcher
	}
	specs := []regionSpec{
		{
			name:          "odesa",
			file:          "odesa.json",
			urlKey:        "ODESA_URL",
			defaultURL:    defaultOdesaURL,
			stratKey:      "ODESA_STRATEGIES",
			defaultStrats: "http,lightpanda",
		},
		{
			name:          "kyiv-region",
			file:          "kyiv-region.json",
			urlKey:        "KYIV_REGION_URL",
			defaultURL:    defaultKyivRegionURL,
			stratKey:      "KYIV_REGION_STRATEGIES",
			defaultStrats: "lightpanda",
		},
		{
			name:          "zhytomyr",
			file:          "zhytomyr.json",
			urlKey:        "ZHYTOMYR_URL",
			defaultURL:    defaultZhytomyrURL,
			stratKey:      "ZHYTOMYR_STRATEGIES",
			defaultStrats: "off",
			parse:         ztoe.Parse,
			confirm:       fetch.NewHTTP(zhytomyrUserAgent, fetch.DefaultMaxHTMLBytes),
		},
	}

	var regions []scheduler.RegionConfig
	for _, sp := range specs {
		rawStrats := strings.TrimSpace(getenv(sp.stratKey))
		if rawStrats == "" {
			rawStrats = sp.defaultStrats
		}
		if strings.EqualFold(rawStrats, "off") || strings.EqualFold(rawStrats, "none") {
			continue
		}
		var fetchers []fetch.Fetcher
		for _, tok := range strings.Split(rawStrats, ",") {
			name := strings.ToLower(strings.TrimSpace(tok))
			if name == "" {
				continue
			}
			f, ok := registry[name]
			if !ok {
				return config{}, fmt.Errorf("unknown strategy %q in %s (allowed: http, lightpanda, chrome, off)", name, sp.stratKey)
			}
			if sp.confirm != nil && name == sp.confirm.Name() {
				return config{}, fmt.Errorf("strategy %q in %s is the one that confirms the others", name, sp.stratKey)
			}
			if sp.name == "kyiv-region" && name == "lightpanda" {
				f = fetch.NewCDP("lightpanda", lightpandaURL, fetch.CDPOptions{
					SettleTimeout:  cdpSettle,
					PersistCookies: true,
					Logger:         logger,
				})
			}
			fetchers = append(fetchers, f)
		}
		if len(fetchers) == 0 {
			continue
		}
		regions = append(regions, scheduler.RegionConfig{
			Name:     sp.name,
			File:     sp.file,
			URL:      strOr(sp.urlKey, sp.defaultURL),
			Fetchers: fetchers,
			Parse:    sp.parse,
			Confirm:  sp.confirm,
		})
	}

	return config{
		DataDir:      strOr("DATA_DIR", defaultDataDir),
		ListenAddr:   strOr("LISTEN_ADDR", defaultListenAddr),
		PollInterval: pollInterval,
		FetchTimeout: fetchTimeout,
		LogLevel:     level,
		Logger:       logger,
		Regions:      regions,
	}, nil
}

func parseLogLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug, nil
	case "info", "":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, fmt.Errorf("unknown LOG_LEVEL %q", raw)
	}
}

func main() {
	once := flag.Bool("once", false, "fetch all enabled regions once, write output files, and exit")
	parseFile := flag.String("parse-file", "", "parse and validate a saved HTML file offline, printing JSON to stdout")
	readAtFlag := flag.String("read-at", "", "optional RFC3339 UTC timestamp override for --parse-file (defaults to now)")
	flag.Parse()

	if *parseFile != "" {
		if err := runParseFile(*parseFile, *readAtFlag); err != nil {
			fmt.Fprintf(os.Stderr, "parse error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		os.Exit(1)
	}

	logger := cfg.Logger

	st, err := store.New(cfg.DataDir, []string{"odesa.json", "kyiv-region.json", "zhytomyr.json"})
	if err != nil {
		logger.Error("init store failed", "err", err)
		os.Exit(1)
	}

	sched := scheduler.New(scheduler.Options{
		Store:        st,
		Regions:      cfg.Regions,
		PollInterval: cfg.PollInterval,
		Backoff:      scheduler.DefaultBackoff(),
		FetchTimeout: cfg.FetchTimeout,
		Logger:       logger,
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if *once {
		if err := sched.RunOnce(ctx); err != nil {
			logger.Error("one-shot fetch completed with errors", "err", err)
			os.Exit(1)
		}
		return
	}

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           st.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("http server listening", "addr", cfg.ListenAddr, "dataDir", cfg.DataDir)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	schedDone := make(chan error, 1)
	go func() {
		schedDone <- sched.Run(ctx)
	}()

	select {
	case srvErr := <-errCh:
		if srvErr != nil {
			logger.Error("http server failed", "err", srvErr)
			stop()
			<-schedDone
			os.Exit(1)
		}
	case <-ctx.Done():
		logger.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), httpShutdownGracePeriod)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Warn("http shutdown error", "err", err)
		}
		<-schedDone
	}
}

func runParseFile(path, readAtOverride string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	readAt := time.Now().UTC()
	if readAtOverride != "" {
		parsed, err := time.Parse(time.RFC3339, readAtOverride)
		if err != nil {
			return fmt.Errorf("invalid --read-at %q: %w", readAtOverride, err)
		}
		readAt = parsed.UTC()
	}
	res, err := parse.ParsePage(string(raw), readAt)
	if err != nil {
		return err
	}
	if res.AttentionMissing {
		fmt.Fprintln(os.Stderr, "warning: .m-attention__text element missing from HTML; wrote null")
	}
	_, err = fmt.Println(string(res.JSON))
	return err
}
