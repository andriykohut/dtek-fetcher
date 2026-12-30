package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/andriykohut/outages-fetcher/internal/fetch"
	"github.com/andriykohut/outages-fetcher/internal/parse"
)

const (
	defaultPollInterval    = 5 * time.Minute
	defaultFetchTimeout    = 60 * time.Second
	fallbackHTTPMaxTimeout = 15 * time.Second
	checkTimeout           = 15 * time.Second

	// maxPageAge bounds how late a new banner is noticed, because a check covers only the schedule.
	maxPageAge = 15 * time.Minute
)

// updateChecker is a fetch.Fetcher that can ask whether the schedule has changed without loading the page.
type updateChecker interface {
	Unchanged(ctx context.Context, targetURL, factUpdate string) (bool, error)
}

// sessionManager is an optional hook on a fetch.Fetcher that preserves session cookies across polls.
type sessionManager interface {
	CommitSession()
	ResetSession()
}

// pageRead describes the page that a region's file comes from. The zero value stands for none.
type pageRead struct {
	at         time.Time
	factUpdate string
	checker    updateChecker // nil if the strategy that loaded the page has no check, or the page no schedule
	confirmed  string        // the content that RegionConfig.Confirm has read too
}

// FileWriter writes validated schedule bytes atomically.
type FileWriter interface {
	WriteAtomic(filename string, data []byte) error
}

// RegionConfig defines one region to poll and its ordered strategy chain.
type RegionConfig struct {
	Name     string
	File     string
	URL      string
	Fetchers []fetch.Fetcher
	// Parse makes the file from the page. Nil stands for parse.ParsePage, for the pages of DTEK.
	Parse func(page string, readAt time.Time) (parse.Result, error)
	// Confirm loads the page a second time whenever its content has changed. The file is written only if both have the
	// same content. Nil means that one reading is enough.
	Confirm fetch.Fetcher
}

// Options configures a Scheduler.
type Options struct {
	Store        FileWriter
	Regions      []RegionConfig
	PollInterval time.Duration
	Backoff      []time.Duration
	FetchTimeout time.Duration
	// Jitter changes the wait after each read. Nil makes it up to a fifth shorter or longer, at random.
	Jitter func(time.Duration) time.Duration
	Now    func() time.Time
	Sleep  func(ctx context.Context, d time.Duration) error
	Logger *slog.Logger
}

// DefaultBackoff returns the per-region failure backoff sequence: 5m, 5m, 10m, 15m, 30m...
func DefaultBackoff() []time.Duration {
	return []time.Duration{
		5 * time.Minute,
		5 * time.Minute,
		10 * time.Minute,
		15 * time.Minute,
		30 * time.Minute,
	}
}

// Scheduler polls regions sequentially with independent per-region failure backoff.
type Scheduler struct {
	store        FileWriter
	regions      []RegionConfig
	pollInterval time.Duration
	backoff      []time.Duration
	fetchTimeout time.Duration
	jitter       func(time.Duration) time.Duration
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
	jitter := opts.Jitter
	if jitter == nil {
		jitter = varyByAFifth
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
		jitter:       jitter,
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
		if _, err := s.runRegion(ctx, r, pageRead{}); err != nil {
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
	pages := make([]pageRead, len(s.regions))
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
			if s.unchanged(ctx, region, pages[i]) {
				nextRun[i] = s.now().Add(s.jitter(s.pollInterval))
				if due := s.pageDue(pages[i]); due.Before(nextRun[i]) {
					nextRun[i] = due
				}
				continue
			}
			page, err := s.runRegion(ctx, region, pages[i])
			pages[i] = page
			if err != nil {
				failures[i]++
				delay := s.jitter(s.backoffDelay(failures[i]))
				nextRun[i] = s.now().Add(delay)
				s.logger.Error("region fetch failed",
					"region", region.Name,
					"consecutiveFailures", failures[i],
					"nextRetryIn", delay.Round(time.Second).String(),
					"err", err,
				)
			} else {
				failures[i] = 0
				nextRun[i] = s.now().Add(s.jitter(s.pollInterval))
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

// pageDue returns when the page must be loaded again, early enough that every region can use up its timeout first.
func (s *Scheduler) pageDue(page pageRead) time.Time {
	return page.at.Add(maxPageAge - time.Duration(len(s.regions))*s.fetchTimeout)
}

// unchanged reports whether the file made from page can stay as it is. It is false whenever that is not certain.
func (s *Scheduler) unchanged(ctx context.Context, region RegionConfig, page pageRead) bool {
	now := s.now()
	if page.checker == nil || !now.Before(s.pageDue(page)) || !parse.SameDay(now, page.at) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	same, err := page.checker.Unchanged(ctx, region.URL, page.factUpdate)
	if err != nil {
		s.logger.Warn("check failed, loading the page", "region", region.Name, "err", err)
		return false
	}
	if same {
		s.logger.Info("region unchanged", "region", region.Name, "factUpdate", page.factUpdate)
	}
	return same
}

// runRegion loads the region's page and writes its file. The returned pageRead is zero after an error. last is the one of
// the run before.
func (s *Scheduler) runRegion(ctx context.Context, region RegionConfig, last pageRead) (pageRead, error) {
	if len(region.Fetchers) == 0 {
		return pageRead{}, errors.New("no fetch strategies configured")
	}

	parsePage := region.Parse
	if parsePage == nil {
		parsePage = parse.ParsePage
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

		sm, _ := fetcher.(sessionManager)
		startedAt := s.now()
		htmlDoc, fetchErr := fetcher.Fetch(attemptCtx, region.URL)
		if attemptCancel != nil {
			attemptCancel()
		}
		if fetchErr != nil {
			if sm != nil {
				sm.ResetSession()
			}
			attemptErrs = append(attemptErrs, fmt.Sprintf("%s fetch: %v", fetcher.Name(), fetchErr))
			s.logger.Warn("strategy fetch failed",
				"region", region.Name,
				"strategy", fetcher.Name(),
				"err", fetchErr,
			)
			continue
		}

		res, parseErr := parsePage(htmlDoc, s.now())
		if parseErr != nil {
			if sm != nil {
				sm.ResetSession()
			}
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

		if region.Confirm != nil && res.Content != last.confirmed {
			if err := confirm(regionCtx, region, parsePage, fetcher.Name(), res.Content, s.now()); err != nil {
				return pageRead{}, err
			}
		}

		if sm != nil {
			sm.CommitSession()
		}

		if err := s.store.WriteAtomic(region.File, res.JSON); err != nil {
			return pageRead{}, fmt.Errorf("write %s: %w", region.File, err)
		}

		s.logger.Info("region updated",
			"region", region.Name,
			"file", region.File,
			"strategy", fetcher.Name(),
			"factUpdate", res.FactUpdate,
			"days", res.DayCount,
			"bytes", len(res.JSON),
		)
		var checker updateChecker
		if res.FactUpdate != "" {
			checker, _ = fetcher.(updateChecker)
		}
		return pageRead{at: startedAt, factUpdate: res.FactUpdate, checker: checker, confirmed: res.Content}, nil
	}

	return pageRead{}, errors.New(strings.Join(attemptErrs, "; "))
}

// confirm returns an error unless region.Confirm reads the same content from the page as the strategy first did.
func confirm(
	ctx context.Context,
	region RegionConfig,
	parsePage func(string, time.Time) (parse.Result, error),
	first, content string,
	now time.Time,
) error {
	second := region.Confirm.Name()
	page, err := region.Confirm.Fetch(ctx, region.URL)
	if err != nil {
		return fmt.Errorf("confirm with %s: %w", second, err)
	}
	res, err := parsePage(page, now)
	if err != nil {
		return fmt.Errorf("confirm with %s: %w", second, err)
	}
	if res.Content != content {
		return fmt.Errorf("%s and %s read different schedules: %s and %s", first, second, content, res.Content)
	}
	return nil
}

func varyByAFifth(d time.Duration) time.Duration {
	return d - d/5 + rand.N(2*d/5+1)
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
