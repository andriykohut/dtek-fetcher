package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/andriykohut/dtek-fetcher/internal/fetch"
	"github.com/andriykohut/dtek-fetcher/internal/parse"
)

const (
	defaultPollInterval    = 5 * time.Minute
	defaultFetchTimeout    = 60 * time.Second
	fallbackHTTPMaxTimeout = 15 * time.Second
)

// FileWriter writes validated schedule bytes atomically.
type FileWriter interface {
	WriteAtomic(filename string, data []byte) error
}

// RegionConfig defines one DTEK region to poll and its ordered strategy chain.
type RegionConfig struct {
	Name     string
	File     string
	URL      string
	Fetchers []fetch.Fetcher
}

// Options configures a Scheduler.
type Options struct {
	Store        FileWriter
	Regions      []RegionConfig
	PollInterval time.Duration
	Backoff      []time.Duration
	FetchTimeout time.Duration
	Now          func() time.Time
	Sleep        func(ctx context.Context, d time.Duration) error
	Logger       *slog.Logger
}

// DefaultBackoff returns the per-region failure backoff sequence: 5m, 5m, 10m, 15m...
func DefaultBackoff() []time.Duration {
	return []time.Duration{
		5 * time.Minute,
		5 * time.Minute,
		10 * time.Minute,
		15 * time.Minute,
	}
}

// Scheduler polls regions sequentially with independent per-region failure backoff.
type Scheduler struct {
	store        FileWriter
	regions      []RegionConfig
	pollInterval time.Duration
	backoff      []time.Duration
	fetchTimeout time.Duration
	now          func() time.Time
	sleep        func(ctx context.Context, d time.Duration) error
	logger       *slog.Logger
}

// New creates a Scheduler with defaults filled in for zero-valued options.
func New(opts Options) *Scheduler {
	poll := opts.PollInterval
	if poll <= 0 {
		poll = defaultPollInterval
	}
	backoff := opts.Backoff
	if len(backoff) == 0 {
		backoff = DefaultBackoff()
	}
	timeout := opts.FetchTimeout
	if timeout <= 0 {
		timeout = defaultFetchTimeout
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = defaultSleep
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Scheduler{
		store:        opts.Store,
		regions:      opts.Regions,
		pollInterval: poll,
		backoff:      backoff,
		fetchTimeout: timeout,
		now:          nowFn,
		sleep:        sleepFn,
		logger:       logger,
	}
}

// RunOnce fetches every configured region once sequentially. Returns an error
// if any region failed across all its configured strategies.
func (s *Scheduler) RunOnce(ctx context.Context) error {
	var errs []error
	for _, r := range s.regions {
		if err := s.runRegion(ctx, r); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", r.Name, err))
		}
	}
	return errors.Join(errs...)
}

// Run loops sequentially until ctx is cancelled, respecting per-region backoff.
func (s *Scheduler) Run(ctx context.Context) error {
	if len(s.regions) == 0 {
		<-ctx.Done()
		return ctx.Err()
	}

	nextRun := make([]time.Time, len(s.regions))
	failures := make([]int, len(s.regions))
	start := s.now()
	for i := range nextRun {
		nextRun[i] = start
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		ranAny := false
		for i, region := range s.regions {
			if err := ctx.Err(); err != nil {
				return err
			}
			if s.now().Before(nextRun[i]) {
				continue
			}
			ranAny = true
			if err := s.runRegion(ctx, region); err != nil {
				failures[i]++
				delay := s.backoffDelay(failures[i])
				nextRun[i] = s.now().Add(delay)
				s.logger.Error("region fetch failed",
					"region", region.Name,
					"consecutiveFailures", failures[i],
					"nextRetryIn", delay.String(),
					"err", err,
				)
			} else {
				failures[i] = 0
				nextRun[i] = s.now().Add(s.pollInterval)
			}
		}

		if err := ctx.Err(); err != nil {
			return err
		}

		earliest := nextRun[0]
		for _, t := range nextRun[1:] {
			if t.Before(earliest) {
				earliest = t
			}
		}
		wait := earliest.Sub(s.now())
		if wait <= 0 {
			if !ranAny {
				wait = time.Second
			} else {
				continue
			}
		}
		if err := s.sleep(ctx, wait); err != nil {
			return err
		}
	}
}

func (s *Scheduler) backoffDelay(consecutiveFailures int) time.Duration {
	idx := consecutiveFailures - 1
	if idx < 0 {
		return s.pollInterval
	}
	if idx >= len(s.backoff) {
		idx = len(s.backoff) - 1
	}
	return s.backoff[idx]
}

func (s *Scheduler) runRegion(ctx context.Context, region RegionConfig) error {
	if len(region.Fetchers) == 0 {
		return errors.New("no fetch strategies configured")
	}

	regionCtx, regionCancel := context.WithTimeout(ctx, s.fetchTimeout)
	defer regionCancel()

	var attemptErrs []string
	for i, fetcher := range region.Fetchers {
		attemptCtx := regionCtx
		var attemptCancel context.CancelFunc

		// When a strategy precedes fallbacks, split the remaining budget evenly so
		// one hanging strategy cannot starve the rest; http keeps its tighter cap.
		remainingStrategies := len(region.Fetchers) - i
		if remainingStrategies > 1 {
			if deadline, ok := regionCtx.Deadline(); ok {
				remaining := time.Until(deadline)
				capDur := remaining / time.Duration(remainingStrategies)
				if fetcher.Name() == "http" {
					capDur = min(fallbackHTTPMaxTimeout, capDur)
				}
				if capDur > 0 {
					attemptCtx, attemptCancel = context.WithTimeout(regionCtx, capDur)
				}
			}
		}

		htmlDoc, fetchErr := fetcher.Fetch(attemptCtx, region.URL)
		if attemptCancel != nil {
			attemptCancel()
		}
		if fetchErr != nil {
			attemptErrs = append(attemptErrs, fmt.Sprintf("%s fetch: %v", fetcher.Name(), fetchErr))
			s.logger.Warn("strategy fetch failed",
				"region", region.Name,
				"strategy", fetcher.Name(),
				"err", fetchErr,
			)
			continue
		}

		res, parseErr := parse.ParsePage(htmlDoc, s.now())
		if parseErr != nil {
			attemptErrs = append(attemptErrs, fmt.Sprintf("%s parse: %v", fetcher.Name(), parseErr))
			s.logger.Warn("strategy returned unusable page",
				"region", region.Name,
				"strategy", fetcher.Name(),
				"bytes", len(htmlDoc),
				"err", parseErr,
			)
			continue
		}

		if res.AttentionMissing {
			s.logger.Warn("m-attention__text banner missing from page; wrote null",
				"region", region.Name,
				"strategy", fetcher.Name(),
			)
		}

		if err := s.store.WriteAtomic(region.File, res.JSON); err != nil {
			return fmt.Errorf("write %s: %w", region.File, err)
		}

		s.logger.Info("region updated",
			"region", region.Name,
			"file", region.File,
			"strategy", fetcher.Name(),
			"factUpdate", res.FactUpdate,
			"days", res.DayCount,
			"bytes", len(res.JSON),
		)
		return nil
	}

	return errors.New(strings.Join(attemptErrs, "; "))
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
