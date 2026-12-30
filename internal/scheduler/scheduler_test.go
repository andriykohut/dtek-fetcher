package scheduler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andriykohut/outages-fetcher/internal/fetch"
	"github.com/andriykohut/outages-fetcher/internal/parse"
	"github.com/andriykohut/outages-fetcher/internal/store"
)

type stubFetcher struct {
	name string
	fn   func(ctx context.Context, url string) (string, error)
}

func (s *stubFetcher) Name() string { return s.name }
func (s *stubFetcher) Fetch(ctx context.Context, url string) (string, error) {
	return s.fn(ctx, url)
}

func validHTMLFor(t time.Time) string {
	loc, _ := time.LoadLocation("Europe/Kyiv")
	k := t.In(loc)
	mid := time.Date(k.Year(), k.Month(), k.Day(), 0, 0, 0, 0, loc).Unix()
	update := k.Format("02.01.2006 15:04")
	return fmt.Sprintf(`<html><body><div class="m-attention__text">Працюємо</div><script>DisconSchedule.fact = {"update":"%s","today":%d,"data":[]};</script></body></html>`, update, mid)
}

func TestScheduler_FallbackStrategyOnCheckPageAndPreservesOldFileOnError(t *testing.T) {
	dir := t.TempDir()
	st, err := store.New(dir, []string{"odesa.json"})
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}

	now := time.Date(2026, 12, 26, 7, 20, 0, 0, time.UTC)
	var calls []string

	httpStub := &stubFetcher{
		name: "http",
		fn: func(_ context.Context, _ string) (string, error) {
			calls = append(calls, "http")
			// 200 OK check page (212-byte style) without DisconSchedule.fact
			return `<html><script src="/_Incapsula"></script></html>`, nil
		},
	}
	cdpFail := false
	cdpStub := &stubFetcher{
		name: "lightpanda",
		fn: func(_ context.Context, _ string) (string, error) {
			calls = append(calls, "lightpanda")
			if cdpFail {
				return "", errors.New("network down")
			}
			return validHTMLFor(now), nil
		},
	}

	sched := New(Options{
		Store:        st,
		PollInterval: 5 * time.Minute,
		FetchTimeout: 5 * time.Second,
		Now:          func() time.Time { return now },
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Regions: []RegionConfig{{
			Name:     "odesa",
			File:     "odesa.json",
			URL:      "https://example.test/odesa",
			Fetchers: []fetch.Fetcher{httpStub, cdpStub},
		}},
	})

	// First run: http returns check page -> falls back to lightpanda -> writes valid file.
	if err := sched.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce 1: %v", err)
	}
	if strings.Join(calls, ",") != "http,lightpanda" {
		t.Fatalf("expected fallback order http,lightpanda; got %v", calls)
	}
	firstContent, err := os.ReadFile(filepath.Join(dir, "odesa.json"))
	if err != nil {
		t.Fatalf("ReadFile 1: %v", err)
	}
	if !strings.Contains(string(firstContent), `"readAt":"2026-12-26T07:20:00Z"`) {
		t.Fatalf("unexpected first file: %s", string(firstContent))
	}

	// Second run fails on both strategies: old file must stay completely intact!
	now = now.Add(5 * time.Minute)
	cdpFail = true
	if err := sched.RunOnce(context.Background()); err == nil {
		t.Fatalf("expected RunOnce 2 to fail")
	}
	afterFailContent, err := os.ReadFile(filepath.Join(dir, "odesa.json"))
	if err != nil {
		t.Fatalf("ReadFile after fail: %v", err)
	}
	if string(afterFailContent) != string(firstContent) {
		t.Fatalf("old file was modified on error:\ngot:  %s\nwant: %s", string(afterFailContent), string(firstContent))
	}
}

// exactly is a jitter that leaves each wait as it is.
func exactly(d time.Duration) time.Duration { return d }

func TestScheduler_BackoffProgressionAndRecovery(t *testing.T) {
	dir := t.TempDir()
	st, err := store.New(dir, []string{"odesa.json", "kyiv-region.json"})
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}

	currentTime := time.Date(2026, 12, 26, 8, 0, 0, 0, time.UTC)
	var (
		mu             sync.Mutex
		odesaTimes     []time.Time
		kyivTimes      []time.Time
		odesaAttempts  int
		inFlight       int
		maxConcurrency int
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	odesaFetcher := &stubFetcher{
		name: "http",
		fn: func(_ context.Context, _ string) (string, error) {
			mu.Lock()
			inFlight++
			if inFlight > maxConcurrency {
				maxConcurrency = inFlight
			}
			odesaTimes = append(odesaTimes, currentTime)
			odesaAttempts++
			attempt := odesaAttempts
			mu.Unlock()
			defer func() {
				mu.Lock()
				inFlight--
				mu.Unlock()
			}()

			// Fail 6 times (delays: 5m, 5m, 10m, 15m, 30m, 30m), then succeed on 7th, then succeed on 8th (5m later) and cancel.
			if attempt <= 6 {
				return "", errors.New("offline")
			}
			if attempt >= 8 {
				cancel()
			}
			return validHTMLFor(currentTime), nil
		},
	}

	kyivFetcher := &stubFetcher{
		name: "http",
		fn: func(_ context.Context, _ string) (string, error) {
			mu.Lock()
			inFlight++
			if inFlight > maxConcurrency {
				maxConcurrency = inFlight
			}
			kyivTimes = append(kyivTimes, currentTime)
			mu.Unlock()
			defer func() {
				mu.Lock()
				inFlight--
				mu.Unlock()
			}()
			return validHTMLFor(currentTime), nil
		},
	}

	sched := New(Options{
		Store:        st,
		PollInterval: 5 * time.Minute,
		Backoff:      DefaultBackoff(),
		Jitter:       exactly,
		FetchTimeout: 5 * time.Second,
		Now:          func() time.Time { return currentTime },
		Sleep: func(ctx context.Context, d time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}
			currentTime = currentTime.Add(d)
			return nil
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Regions: []RegionConfig{
			{Name: "odesa", File: "odesa.json", URL: "https://example.test/odesa", Fetchers: []fetch.Fetcher{odesaFetcher}},
			{Name: "kyiv-region", File: "kyiv-region.json", URL: "https://example.test/kyiv", Fetchers: []fetch.Fetcher{kyivFetcher}},
		},
	})

	if err := sched.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	if maxConcurrency != 1 {
		t.Fatalf("expected strictly sequential execution (maxConcurrency=1), got %d", maxConcurrency)
	}

	// Verify Odesa failure backoff intervals: 5m, 5m, 10m, 15m, 30m, 30m, then reset to 5m after recovery!
	wantDeltas := []time.Duration{
		5 * time.Minute,
		5 * time.Minute,
		10 * time.Minute,
		15 * time.Minute,
		30 * time.Minute,
		30 * time.Minute,
		5 * time.Minute,
	}
	if len(odesaTimes) != len(wantDeltas)+1 {
		t.Fatalf("expected %d odesa attempts, got %d (%v)", len(wantDeltas)+1, len(odesaTimes), odesaTimes)
	}
	for i, want := range wantDeltas {
		got := odesaTimes[i+1].Sub(odesaTimes[i])
		if got != want {
			t.Fatalf("odesa interval %d: got %v, want %v", i, got, want)
		}
	}

	// Verify Kyiv stayed independently on its 5m schedule while Odesa backed off.
	for i := 1; i < len(kyivTimes); i++ {
		if got := kyivTimes[i].Sub(kyivTimes[i-1]); got != 5*time.Minute {
			t.Fatalf("kyiv interval %d: got %v, want 5m", i, got)
		}
	}
}

func TestScheduler_WaitsVaryByAFifth(t *testing.T) {
	for _, after := range []string{"page", "check", "failure"} {
		t.Run(after, func(t *testing.T) {
			st, err := store.New(t.TempDir(), []string{"odesa.json"})
			if err != nil {
				t.Fatalf("store.New: %v", err)
			}
			now := time.Date(2026, 12, 26, 8, 0, 0, 0, time.UTC)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var (
				last   string
				checks int
				waits  []time.Duration
			)
			fetcher := &checkingFetcher{
				stubFetcher: stubFetcher{name: "http", fn: func(context.Context, string) (string, error) {
					if after == "failure" {
						last = "failure"
						return "", errors.New("offline")
					}
					last = "page"
					return validHTMLFor(now), nil
				}},
				// Every second check finds a change, so that no wait is cut short because the page is due.
				unchanged: func(string) (bool, error) {
					last = "check"
					checks++
					return checks%2 == 1, nil
				},
			}
			sched := New(Options{
				Store:   st,
				Backoff: []time.Duration{5 * time.Minute},
				Now:     func() time.Time { return now },
				Sleep: func(ctx context.Context, d time.Duration) error {
					if last == after {
						waits = append(waits, d)
					}
					if len(waits) == 100 {
						cancel()
					}
					now = now.Add(d)
					return ctx.Err()
				},
				Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
				Regions: []RegionConfig{{Name: "odesa", File: "odesa.json", URL: "https://example.test/odesa", Fetchers: []fetch.Fetcher{fetcher}}},
			})
			if err := sched.Run(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %v", err)
			}

			shortest, longest := slices.Min(waits), slices.Max(waits)
			if shortest < 4*time.Minute || longest > 6*time.Minute {
				t.Errorf("waits from %v to %v, want them within 4m to 6m", shortest, longest)
			}
			if longest-shortest < time.Minute {
				t.Errorf("waits from %v to %v, want them to differ by more than a minute", shortest, longest)
			}
		})
	}
}

func TestScheduler_HangingFirstBrowserLeavesTimeForSecondBrowser(t *testing.T) {
	dir := t.TempDir()
	st, err := store.New(dir, []string{"kyiv-region.json"})
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}

	now := time.Date(2026, 12, 26, 7, 20, 0, 0, time.UTC)
	var (
		lightpandaRan time.Duration
		chromeBudget  time.Duration
		chromeCalled  bool
	)

	lightpandaStub := &stubFetcher{
		name: "lightpanda",
		fn: func(ctx context.Context, _ string) (string, error) {
			start := time.Now()
			<-ctx.Done()
			lightpandaRan = time.Since(start)
			return "", ctx.Err()
		},
	}
	chromeStub := &stubFetcher{
		name: "chrome",
		fn: func(ctx context.Context, _ string) (string, error) {
			chromeCalled = true
			if dl, ok := ctx.Deadline(); ok {
				chromeBudget = time.Until(dl)
			}
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return validHTMLFor(now), nil
		},
	}

	sched := New(Options{
		Store:        st,
		PollInterval: 5 * time.Minute,
		FetchTimeout: 400 * time.Millisecond,
		Now:          func() time.Time { return now },
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Regions: []RegionConfig{{
			Name:     "kyiv-region",
			File:     "kyiv-region.json",
			URL:      "https://example.test/kyiv",
			Fetchers: []fetch.Fetcher{lightpandaStub, chromeStub},
		}},
	})

	if err := sched.RunOnce(context.Background()); err != nil {
		t.Fatalf("expected chrome fallback to succeed after hanging lightpanda, got: %v", err)
	}
	if !chromeCalled {
		t.Fatalf("expected chrome to be called")
	}
	if lightpandaRan < 120*time.Millisecond || lightpandaRan > 300*time.Millisecond {
		t.Fatalf("expected lightpanda to run for ~200ms (half of 400ms), ran %v", lightpandaRan)
	}
	if chromeBudget < 100*time.Millisecond {
		t.Fatalf("expected chrome to still have ~200ms budget, got %v", chromeBudget)
	}
}

func TestScheduler_StrategyTimeoutBudgets(t *testing.T) {
	now := time.Date(2026, 12, 26, 7, 20, 0, 0, time.UTC)

	cases := []struct {
		name       string
		strategies []string
		wantMin    []time.Duration
		wantMax    []time.Duration
	}{
		{
			name:       "http then lightpanda keeps 15s http cap",
			strategies: []string{"http", "lightpanda"},
			wantMin:    []time.Duration{14 * time.Second, 59 * time.Second},
			wantMax:    []time.Duration{16 * time.Second, 61 * time.Second},
		},
		{
			name:       "lightpanda then chrome splits 60s evenly",
			strategies: []string{"lightpanda", "chrome"},
			wantMin:    []time.Duration{29 * time.Second, 59 * time.Second},
			wantMax:    []time.Duration{31 * time.Second, 61 * time.Second},
		},
		{
			name:       "http then lightpanda then chrome caps http at 15s and splits remainder",
			strategies: []string{"http", "lightpanda", "chrome"},
			wantMin:    []time.Duration{14 * time.Second, 29 * time.Second, 59 * time.Second},
			wantMax:    []time.Duration{16 * time.Second, 31 * time.Second, 61 * time.Second},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			st, err := store.New(dir, []string{"odesa.json"})
			if err != nil {
				t.Fatalf("store.New: %v", err)
			}

			budgets := make([]time.Duration, 0, len(tc.strategies))
			fetchers := make([]fetch.Fetcher, 0, len(tc.strategies))
			for i, name := range tc.strategies {
				isLast := i == len(tc.strategies)-1
				fetchers = append(fetchers, &stubFetcher{
					name: name,
					fn: func(ctx context.Context, _ string) (string, error) {
						dl, ok := ctx.Deadline()
						if !ok {
							t.Fatalf("strategy %s missing deadline", name)
						}
						budgets = append(budgets, time.Until(dl))
						if isLast {
							return validHTMLFor(now), nil
						}
						return "", errors.New("fail fast")
					},
				})
			}

			sched := New(Options{
				Store:        st,
				PollInterval: 5 * time.Minute,
				FetchTimeout: 60 * time.Second,
				Now:          func() time.Time { return now },
				Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
				Regions: []RegionConfig{{
					Name:     "odesa",
					File:     "odesa.json",
					URL:      "https://example.test/odesa",
					Fetchers: fetchers,
				}},
			})

			if err := sched.RunOnce(context.Background()); err != nil {
				t.Fatalf("RunOnce: %v", err)
			}
			if len(budgets) != len(tc.strategies) {
				t.Fatalf("got %d budgets, want %d", len(budgets), len(tc.strategies))
			}
			for i, got := range budgets {
				if got < tc.wantMin[i] || got > tc.wantMax[i] {
					t.Fatalf("strategy %d (%s) budget = %v, want [%v, %v]", i, tc.strategies[i], got, tc.wantMin[i], tc.wantMax[i])
				}
			}
		})
	}
}

type checkingFetcher struct {
	stubFetcher
	unchanged func(factUpdate string) (bool, error)
}

func (c *checkingFetcher) Unchanged(_ context.Context, _, factUpdate string) (bool, error) {
	return c.unchanged(factUpdate)
}

func TestScheduler_ChecksBetweenPages(t *testing.T) {
	unchanged := func(int) (bool, error) { return true, nil }
	cases := []struct {
		name      string
		start     time.Time
		poll      time.Duration
		check     func(n int) (bool, error)
		pageFails func(n int) bool
		fallback  bool
		emergency bool
		want      []string
	}{
		{
			name:  "no change",
			check: unchanged,
			want:  []string{"page 10:00", "check 10:05", "check 10:10", "page 10:14", "check 10:19", "check 10:24", "page 10:28"},
		},
		{
			name:  "change",
			check: func(n int) (bool, error) { return n != 1, nil },
			want:  []string{"page 10:00", "check 10:05", "page 10:05", "check 10:10", "check 10:15", "page 10:19", "check 10:24", "check 10:29"},
		},
		{
			name:  "failed check",
			check: func(n int) (bool, error) { return false, errors.New("expired session") },
			want: []string{
				"page 10:00", "check 10:05", "page 10:05", "check 10:10", "page 10:10", "check 10:15", "page 10:15",
				"check 10:20", "page 10:20", "check 10:25", "page 10:25", "check 10:30", "page 10:30",
			},
		},
		{
			name:      "no check after a failed page",
			check:     func(n int) (bool, error) { return n != 1, nil },
			pageFails: func(n int) bool { return n == 2 || n == 3 },
			want:      []string{"page 10:00", "check 10:05", "page 10:05", "page 10:10", "page 10:15", "check 10:20", "check 10:25", "page 10:29"},
		},
		{
			name:  "new day in Kyiv",
			start: time.Date(2026, 12, 26, 21, 52, 0, 0, time.UTC),
			check: unchanged,
			want:  []string{"page 23:52", "check 23:57", "page 00:02", "check 00:07", "check 00:12", "page 00:16", "check 00:21"},
		},
		{
			name:  "poll interval above the limit",
			poll:  20 * time.Minute,
			check: unchanged,
			want:  []string{"page 10:00", "page 10:20"},
		},
		{
			name:      "page from a strategy without a check",
			check:     unchanged,
			pageFails: func(int) bool { return true },
			fallback:  true,
			want:      []string{"page 10:00", "page 10:05", "page 10:10", "page 10:15", "page 10:20", "page 10:25", "page 10:30"},
		},
		{
			name:      "page without a schedule",
			check:     unchanged,
			emergency: true,
			want:      []string{"page 10:00", "page 10:05", "page 10:10", "page 10:15", "page 10:20", "page 10:25", "page 10:30"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			st, err := store.New(dir, []string{"odesa.json"})
			if err != nil {
				t.Fatalf("store.New: %v", err)
			}
			now := tc.start
			if now.IsZero() {
				now = time.Date(2026, 12, 26, 8, 0, 0, 0, time.UTC)
			}
			kyiv, _ := time.LoadLocation("Europe/Kyiv")
			end := now.Add(30 * time.Minute)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var (
				got           []string
				pages, checks int
				lastUpdate    string
				lastFile      []byte
			)
			readFile := func() []byte {
				data, err := os.ReadFile(filepath.Join(dir, "odesa.json"))
				if err != nil {
					t.Fatalf("ReadFile: %v", err)
				}
				return data
			}
			checking := &checkingFetcher{
				stubFetcher: stubFetcher{name: "http", fn: func(context.Context, string) (string, error) {
					pages++
					got = append(got, "page "+now.In(kyiv).Format("15:04"))
					if tc.pageFails != nil && tc.pageFails(pages) {
						return "", errors.New("offline")
					}
					if tc.emergency {
						return `<div class="m-attention__text">Введені екстрені відключення.</div>`, nil
					}
					lastUpdate = now.In(kyiv).Format("02.01.2006 15:04")
					return validHTMLFor(now), nil
				}},
				unchanged: func(factUpdate string) (bool, error) {
					checks++
					got = append(got, "check "+now.In(kyiv).Format("15:04"))
					if factUpdate != lastUpdate {
						t.Errorf("check %d asks about %q, want %q", checks, factUpdate, lastUpdate)
					}
					lastFile = readFile()
					return tc.check(checks)
				},
			}
			fetchers := []fetch.Fetcher{checking}
			if tc.fallback {
				fetchers = append(fetchers, &stubFetcher{name: "lightpanda", fn: func(context.Context, string) (string, error) {
					return validHTMLFor(now), nil
				}})
			}

			sched := New(Options{
				Store:        st,
				PollInterval: tc.poll,
				Jitter:       exactly,
				Now:          func() time.Time { return now },
				Sleep: func(ctx context.Context, d time.Duration) error {
					if strings.HasPrefix(got[len(got)-1], "check") && string(readFile()) != string(lastFile) {
						t.Errorf("the file changed after %q", got[len(got)-1])
					}
					if now = now.Add(d); now.After(end) {
						cancel()
					}
					return ctx.Err()
				},
				Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
				Regions: []RegionConfig{{Name: "odesa", File: "odesa.json", URL: "https://example.test/odesa", Fetchers: fetchers}},
			})
			if err := sched.Run(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %v", err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got  %v\nwant %v", got, tc.want)
			}
		})
	}
}

func TestScheduler_BannerIsNeverOlderThan15MinutesWhenAnotherRegionHangs(t *testing.T) {
	st, err := store.New(t.TempDir(), []string{"odesa.json", "kyiv-region.json"})
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	now := time.Date(2026, 12, 26, 8, 0, 0, 0, time.UTC)
	end := now.Add(6 * time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var pageTimes []time.Time
	checks := 0
	odesa := &checkingFetcher{
		stubFetcher: stubFetcher{name: "http", fn: func(context.Context, string) (string, error) {
			now = now.Add(2 * time.Second)
			pageTimes = append(pageTimes, now)
			return validHTMLFor(now), nil
		}},
		unchanged: func(string) (bool, error) { checks++; return true, nil },
	}
	kyiv := &stubFetcher{name: "lightpanda", fn: func(context.Context, string) (string, error) {
		now = now.Add(defaultFetchTimeout)
		return validHTMLFor(now), nil
	}}

	sched := New(Options{
		Store: st,
		Now:   func() time.Time { return now },
		Sleep: func(ctx context.Context, d time.Duration) error {
			if now = now.Add(d); now.After(end) {
				cancel()
			}
			return ctx.Err()
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Regions: []RegionConfig{
			{Name: "odesa", File: "odesa.json", URL: "https://example.test/odesa", Fetchers: []fetch.Fetcher{odesa}},
			{Name: "kyiv-region", File: "kyiv-region.json", URL: "https://example.test/kyiv", Fetchers: []fetch.Fetcher{kyiv}},
		},
	})
	if err := sched.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	for i := 1; i < len(pageTimes); i++ {
		if age := pageTimes[i].Sub(pageTimes[i-1]); age > 15*time.Minute {
			t.Fatalf("page %d came %v after the one before", i, age)
		}
	}
	if checks <= len(pageTimes) {
		t.Fatalf("got %d checks for %d pages, want more checks than pages", checks, len(pageTimes))
	}
}

// confirmedRegion is a region whose page is a word, which is also what the page says. An empty page is an error.
type confirmedRegion struct {
	page, second string
	secondErr    error
	secondReads  int
	written      []string
	now          time.Time
	sched        *Scheduler
}

func (r *confirmedRegion) WriteAtomic(_ string, data []byte) error {
	r.written = append(r.written, string(data))
	return nil
}

func newConfirmedRegion() *confirmedRegion {
	r := &confirmedRegion{now: time.Date(2026, 12, 26, 15, 0, 0, 0, time.UTC)}
	first := &stubFetcher{name: "lightpanda", fn: func(context.Context, string) (string, error) { return r.page, nil }}
	second := &stubFetcher{name: "second", fn: func(context.Context, string) (string, error) {
		r.secondReads++
		return r.second, r.secondErr
	}}
	r.sched = New(Options{
		Store:  r,
		Now:    func() time.Time { return r.now },
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Regions: []RegionConfig{{
			Name:     "zhytomyr",
			File:     "zhytomyr.json",
			URL:      "https://example.test/zhytomyr",
			Fetchers: []fetch.Fetcher{first},
			Parse: func(page string, readAt time.Time) (parse.Result, error) {
				if page == "" {
					return parse.Result{}, errors.New("empty page")
				}
				return parse.Result{JSON: []byte(readAt.Format("15:04 ") + page), Content: page}, nil
			},
			Confirm: second,
		}},
	})
	return r
}

// poll reads the region as Run does, five minutes after the last time, and returns the error.
func (r *confirmedRegion) poll(last *pageRead) error {
	r.now = r.now.Add(5 * time.Minute)
	page, err := r.sched.runRegion(context.Background(), r.sched.regions[0], *last)
	*last = page
	return err
}

func TestScheduler_ConfirmsOnlyChanges(t *testing.T) {
	r := newConfirmedRegion()
	var last pageRead

	r.page, r.second = "A", "A"
	for range 3 {
		if err := r.poll(&last); err != nil {
			t.Fatal(err)
		}
	}
	if r.secondReads != 1 {
		t.Fatalf("%d second reads of an unchanged page", r.secondReads)
	}

	r.page, r.second = "B", "B"
	if err := r.poll(&last); err != nil {
		t.Fatal(err)
	}
	if r.secondReads != 2 {
		t.Fatalf("%d second reads after a change", r.secondReads)
	}
	if want := []string{"15:05 A", "15:10 A", "15:15 A", "15:20 B"}; !slices.Equal(r.written, want) {
		t.Fatalf("written %q", r.written)
	}
}

func TestScheduler_WritesNothingUnconfirmed(t *testing.T) {
	for name, tc := range map[string]struct {
		second string
		err    error
		reason string
	}{
		"other hours":     {second: "false", reason: "lightpanda and second read different schedules"},
		"no second page":  {err: errors.New("timed out"), reason: "timed out"},
		"bad second page": {second: "", reason: "empty page"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newConfirmedRegion()
			var last pageRead
			r.page, r.second = "A", "A"
			if err := r.poll(&last); err != nil {
				t.Fatal(err)
			}

			r.page, r.second, r.secondErr = "B", tc.second, tc.err
			for range 2 {
				if err := r.poll(&last); err == nil || !strings.Contains(err.Error(), tc.reason) {
					t.Fatalf("got %v, want %q", err, tc.reason)
				}
			}
			if !slices.Equal(r.written, []string{"15:05 A"}) || r.secondReads != 3 {
				t.Fatalf("written %q with %d second reads", r.written, r.secondReads)
			}
		})
	}
}

// After an error nothing is known to be confirmed, also when the page is back to what it was.
func TestScheduler_ConfirmsAgainAfterAnError(t *testing.T) {
	r := newConfirmedRegion()
	var last pageRead
	r.page, r.second = "A", "A"
	if err := r.poll(&last); err != nil {
		t.Fatal(err)
	}
	r.page = ""
	if err := r.poll(&last); err == nil {
		t.Fatal("expected an error")
	}
	r.page = "A"
	if err := r.poll(&last); err != nil {
		t.Fatal(err)
	}
	if r.secondReads != 2 {
		t.Fatalf("%d second reads", r.secondReads)
	}
}

type sessionStubFetcher struct {
	stubFetcher
	commits int
	resets  int
}

func (s *sessionStubFetcher) CommitSession() { s.commits++ }
func (s *sessionStubFetcher) ResetSession()  { s.resets++ }

func TestScheduler_SessionCommitAndReset(t *testing.T) {
	now := time.Date(2026, 12, 28, 22, 0, 0, 0, time.UTC)

	cases := []struct {
		name        string
		html        string
		fetchErr    error
		confirm     fetch.Fetcher
		parse       func(string, time.Time) (parse.Result, error)
		wantErr     bool
		wantCommits int
		wantResets  int
	}{
		{
			name:        "valid page commits session",
			html:        validHTMLFor(now),
			wantCommits: 1,
		},
		{
			name:       "bot check resets session",
			html:       `<html><script src="/_Incapsula_Resource"></script></html>`,
			wantErr:    true,
			wantResets: 1,
		},
		{
			name:       "unparseable page resets session",
			html:       `<html><body>not a schedule</body></html>`,
			wantErr:    true,
			wantResets: 1,
		},
		{
			name:       "fetch error resets session",
			fetchErr:   errors.New("timeout"),
			wantErr:    true,
			wantResets: 1,
		},
		{
			name: "failed confirmation does not commit",
			html: "A",
			parse: func(page string, _ time.Time) (parse.Result, error) {
				return parse.Result{JSON: []byte(`{}`), Content: page}, nil
			},
			confirm: &stubFetcher{
				name: "http",
				fn:   func(context.Context, string) (string, error) { return "B", nil },
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.New(t.TempDir(), []string{"kyiv-region.json"})
			if err != nil {
				t.Fatalf("store.New: %v", err)
			}
			f := &sessionStubFetcher{
				stubFetcher: stubFetcher{
					name: "lightpanda",
					fn: func(context.Context, string) (string, error) {
						return tc.html, tc.fetchErr
					},
				},
			}
			sched := New(Options{
				Store:        st,
				FetchTimeout: 5 * time.Second,
				Now:          func() time.Time { return now },
				Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
				Regions: []RegionConfig{{
					Name:     "kyiv-region",
					File:     "kyiv-region.json",
					URL:      "https://example.test/kyiv",
					Fetchers: []fetch.Fetcher{f},
					Parse:    tc.parse,
					Confirm:  tc.confirm,
				}},
			})

			err = sched.RunOnce(context.Background())
			if (err != nil) != tc.wantErr {
				t.Fatalf("RunOnce err = %v, wantErr %v", err, tc.wantErr)
			}
			if f.commits != tc.wantCommits || f.resets != tc.wantResets {
				t.Fatalf("commits=%d resets=%d, want commits=%d resets=%d",
					f.commits, f.resets, tc.wantCommits, tc.wantResets)
			}
		})
	}
}
