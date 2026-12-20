package goandbypasscloudflare

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// BrowserHandle is the pool's view of a browser process.
type BrowserHandle interface {
	PID() int
	Quit()
	Alive() bool
	Dirty() bool
}

type poolSlot struct {
	index    int
	state    string
	jobs     int
	poisoned bool
	browser  BrowserHandle
}

// BrowserStats is one entry in the /browsers response.
type BrowserStats struct {
	Index int    `json:"index"`
	State string `json:"state"`
	Jobs  int    `json:"jobs"`
	PID   *int   `json:"pid"`
}

// PoolStats is the /browsers response payload.
type PoolStats struct {
	Total      int            `json:"total"`
	Available  int            `json:"available"`
	Busy       int            `json:"busy"`
	Restarting int            `json:"restarting"`
	Browsers   []BrowserStats `json:"browsers"`
}

type poolOptions struct {
	launcher func(context.Context) (*Browser, error)
	maxJobs  int
	backoff  []time.Duration
}

// PoolOption customises a BrowserPool (mainly for tests).
type PoolOption func(*poolOptions)

// WithLauncher overrides how browsers are launched.
func WithLauncher(fn func(context.Context) (*Browser, error)) PoolOption {
	return func(o *poolOptions) { o.launcher = fn }
}

// WithMaxJobs sets how many jobs a browser serves before it is recycled.
func WithMaxJobs(n int) PoolOption { return func(o *poolOptions) { o.maxJobs = n } }

// WithBackoff sets the restart backoff schedule.
func WithBackoff(d ...time.Duration) PoolOption { return func(o *poolOptions) { o.backoff = d } }

// BrowserPool keeps N long-lived browsers, leasing one exclusively per job.
type BrowserPool struct {
	cfg      Config
	size     int
	launcher func(context.Context) (*Browser, error)
	maxJobs  int
	backoff  []time.Duration

	mu      sync.Mutex
	slots   []*poolSlot
	idle    chan *poolSlot
	started bool
	stopped bool
	stopCh  chan struct{}
	wg      sync.WaitGroup
	logger  *slog.Logger
}

// NewBrowserPool validates cfg.BrowserCount and builds an unstarted pool.
func NewBrowserPool(cfg Config, opts ...PoolOption) (*BrowserPool, error) {
	if cfg.BrowserCount < 1 {
		return nil, errors.New("browser pool size must be >= 1")
	}
	if cfg.JobTimeout <= 0 {
		cfg.JobTimeout = 120 * time.Second
	}
	o := poolOptions{
		launcher: func(ctx context.Context) (*Browser, error) { return LaunchBrowser(ctx, cfg) },
		maxJobs:  cfg.BrowserMaxJobs,
		backoff:  []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second},
	}
	for _, opt := range opts {
		opt(&o)
	}
	p := &BrowserPool{cfg: cfg, size: cfg.BrowserCount, launcher: o.launcher, maxJobs: o.maxJobs, backoff: o.backoff, stopCh: make(chan struct{}), logger: resolveLogger(cfg)}
	p.slots = make([]*poolSlot, cfg.BrowserCount)
	for i := range p.slots {
		p.slots[i] = &poolSlot{index: i, state: "restarting"}
	}
	return p, nil
}

// Size returns the configured number of slots.
func (p *BrowserPool) Size() int { return p.size }

// Start launches all browsers. A partial failure stops everything already launched.
func (p *BrowserPool) Start(ctx context.Context) error {
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return errors.New("browser pool stopped")
	}
	if p.started {
		p.mu.Unlock()
		return nil
	}
	p.started = true
	p.idle = make(chan *poolSlot, p.size)
	p.mu.Unlock()

	launched := make([]*poolSlot, 0, p.size)
	for _, slot := range p.slots {
		b, err := p.launcher(ctx)
		if err != nil {
			p.logger.Error("browser launch failed; aborting pool start", "slot", slot.index, "error", safeErrorForLog(err))
			for _, s := range launched {
				if s.browser != nil {
					s.browser.Quit()
				}
			}
			p.mu.Lock()
			p.stopped = true
			p.started = false
			select {
			case <-p.stopCh:
			default:
				close(p.stopCh)
			}
			p.mu.Unlock()
			return err
		}
		p.mu.Lock()
		slot.browser = b
		slot.state = "idle"
		slot.jobs = 0
		slot.poisoned = false
		p.mu.Unlock()
		launched = append(launched, slot)
		pid := 0
		kind := ""
		path := ""
		if b != nil {
			pid = b.PID()
			kind = b.Kind()
			path = b.Path()
		}
		p.logger.Debug("browser slot started", "slot", slot.index, "pid", pid, "browser_kind", kind, "browser_path", path)
		if sleeper, ok := slot.browser.(interface{ Suspend() }); ok {
			sleeper.Suspend()
		}
		p.idle <- slot
	}
	kind, path := "", ""
	if len(p.slots) > 0 && p.slots[0].browser != nil {
		if b, ok := p.slots[0].browser.(*Browser); ok {
			kind, path = b.Kind(), b.Path()
		}
	}
	p.logger.Info("browser pool started", "browsers", p.size, "browser_kind", kind, "browser_path", path)
	return nil
}

// Stats returns the current pool state.
func (p *BrowserPool) Stats() PoolStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := PoolStats{Total: len(p.slots), Browsers: make([]BrowserStats, 0, len(p.slots))}
	for _, s := range p.slots {
		bs := BrowserStats{Index: s.index, State: s.state, Jobs: s.jobs}
		switch s.state {
		case "idle":
			st.Available++
		case "busy":
			st.Busy++
		case "restarting":
			st.Restarting++
		}
		if s.browser != nil && s.state != "restarting" {
			pid := s.browser.PID()
			bs.PID = &pid
		}
		st.Browsers = append(st.Browsers, bs)
	}
	return st
}

// Lease is exclusive ownership of one browser slot until Release.
type Lease struct {
	pool *BrowserPool
	slot *poolSlot
}

// Browser returns the concrete browser for this lease (nil for fake launches).
func (l *Lease) Browser() *Browser {
	if b, ok := l.slot.browser.(*Browser); ok {
		return b
	}
	return nil
}

// Alive reports whether the leased browser is usable.
func (l *Lease) Alive() bool {
	return l.slot.browser != nil && l.slot.browser.Alive()
}

// Acquire waits for an idle browser or returns when ctx is cancelled.
func (p *BrowserPool) Acquire(ctx context.Context) (*Lease, error) {
	p.mu.Lock()
	if !p.started || p.stopped {
		p.mu.Unlock()
		return nil, errors.New("browser pool is not running")
	}
	idle := p.idle
	p.mu.Unlock()
	select {
	case slot := <-idle:
		p.mu.Lock()
		if p.stopped {
			p.mu.Unlock()
			if slot.browser != nil {
				slot.browser.Quit()
			}
			return nil, errors.New("browser pool stopped")
		}
		slot.state = "busy"
		p.mu.Unlock()
		if waker, ok := slot.browser.(interface{ Resume() }); ok {
			waker.Resume()
		}
		return &Lease{pool: p, slot: slot}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.stopCh:
		return nil, errors.New("browser pool stopped")
	}
}

// Release returns the browser, recycling or restarting it as needed.
func (l *Lease) Release(poison bool) {
	if l == nil || l.pool == nil {
		return
	}
	p, slot := l.pool, l.slot
	p.mu.Lock()
	slot.jobs++
	if poison {
		slot.poisoned = true
	}
	if p.stopped {
		b := slot.browser
		p.mu.Unlock()
		if b != nil {
			b.Quit()
		}
		return
	}
	needsRestart := slot.poisoned || (p.maxJobs > 0 && slot.jobs >= p.maxJobs) || slot.browser == nil || !slot.browser.Alive() || slot.browser.Dirty()
	if needsRestart {
		reason := "browser_unhealthy"
		switch {
		case slot.poisoned:
			reason = "poisoned"
		case p.maxJobs > 0 && slot.jobs >= p.maxJobs:
			reason = "max_jobs_reached"
		case slot.browser == nil:
			reason = "missing_browser"
		case !slot.browser.Alive():
			reason = "process_dead"
		case slot.browser.Dirty():
			reason = "dirty_context"
		}
		slot.state = "restarting"
		p.logger.Warn("browser slot scheduled for restart", "slot", slot.index, "jobs", slot.jobs, "reason", reason)
		p.mu.Unlock()
		p.restart(slot)
		return
	}
	slot.state = "idle"
	p.mu.Unlock()
	if sleeper, ok := slot.browser.(interface{ Suspend() }); ok {
		sleeper.Suspend()
	}
	select {
	case p.idle <- slot:
	case <-p.stopCh:
	}
}

func (p *BrowserPool) restart(slot *poolSlot) {
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		p.mu.Lock()
		old := slot.browser
		p.mu.Unlock()
		if old != nil {
			old.Quit()
		}
		attempt := 0
		for {
			p.mu.Lock()
			stopped := p.stopped
			p.mu.Unlock()
			if stopped {
				return
			}
			ctx, cancel := context.WithCancel(context.Background())
			go func() {
				select {
				case <-p.stopCh:
					cancel()
				case <-ctx.Done():
				}
			}()
			p.logger.Debug("restarting browser slot", "slot", slot.index, "attempt", attempt+1)
			b, err := p.launcher(ctx)
			cancel()
			if err == nil {
				p.mu.Lock()
				if p.stopped {
					p.mu.Unlock()
					b.Quit()
					return
				}
				slot.browser = b
				slot.jobs = 0
				slot.poisoned = false
				slot.state = "idle"
				p.mu.Unlock()
				pid := 0
				kind := ""
				path := ""
				if b != nil {
					pid = b.PID()
					kind = b.Kind()
					path = b.Path()
				}
				p.logger.Debug("browser slot restarted", "slot", slot.index, "pid", pid, "browser_kind", kind, "browser_path", path, "attempts", attempt+1)
				if sleeper, ok := slot.browser.(interface{ Suspend() }); ok {
					sleeper.Suspend()
				}
				select {
				case p.idle <- slot:
				case <-p.stopCh:
					b.Quit()
				}
				return
			}
			delay := p.backoff[len(p.backoff)-1]
			if attempt < len(p.backoff) {
				delay = p.backoff[attempt]
			}
			p.logger.Error("browser relaunch failed", "slot", slot.index, "attempt", attempt+1, "retry_in_ms", delay.Milliseconds(), "error", safeErrorForLog(err))
			attempt++
			select {
			case <-time.After(delay):
			case <-p.stopCh:
				return
			}
		}
	}()
}

// Stop quits every browser, including leased ones, and waits briefly for restarts to unwind.
func (p *BrowserPool) Stop() {
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return
	}
	p.stopped = true
	close(p.stopCh)
	browsers := make([]BrowserHandle, 0, len(p.slots))
	for _, s := range p.slots {
		if s.browser != nil {
			browsers = append(browsers, s.browser)
		}
	}
	p.mu.Unlock()
	p.logger.Info("stopping browser pool", "browsers", len(browsers))
	for _, b := range browsers {
		b.Quit()
	}
	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
	}
}
