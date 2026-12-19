package goandbypasscloudflare

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func fakeBrowser(pid int) *Browser {
	return &Browser{
		pid:    pid,
		exitCh: make(chan struct{}),
		conn:   &cdpConn{closed: make(chan struct{}), pending: map[int]chan cdpMessage{}},
	}
}

func poolCfg(n int) Config {
	cfg := DefaultConfig()
	cfg.BrowserCount = n
	cfg.JobTimeout = time.Second
	return cfg
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal(msg)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestBrowserArgsAndExplicitBrowser(t *testing.T) {
	args := browserArgs("en-US")
	joined := strings.Join(args, "\n")
	for _, want := range []string{
		"--no-first-run", "--no-default-browser-check", "--disable-dev-shm-usage",
		"--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
		"--lang=en-US", "--accept-lang=en-US,en",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("browser args missing %q", want)
		}
	}
	if strings.Contains(joined, "host-resolver-rules") || strings.Contains(joined, "MAP ") {
		t.Errorf("unexpected browser args: %v", args)
	}
	if strings.Contains(joined, "pref") || strings.Contains(joined, "eager") {
		t.Errorf("unexpected args: %v", args)
	}
	for _, a := range args {
		if strings.Contains(a, "q=") {
			t.Errorf("accept-lang must not have q weights: %s", a)
		}
	}
	if AcceptLanguage("en-US") != "en-US,en;q=0.9" || AcceptLanguage("de") != "de" {
		t.Fatal("AcceptLanguage mismatch")
	}

	_, _, err := FindBrowser(filepath.Join(t.TempDir(), "missing-browser"))
	if err == nil || !strings.Contains(err.Error(), "CF_BROWSER_PATH does not exist") {
		t.Fatalf("unexpected explicit missing error: %v", err)
	}
	bin := filepath.Join(t.TempDir(), "chromium")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, kind, err := FindBrowser(bin)
	if err != nil || got != bin || kind != browserKindChromium {
		t.Fatalf("FindBrowser(explicit) = %q, %q, %v", got, kind, err)
	}
}

func TestPoolNoBrowserCount(t *testing.T) {
	if _, err := NewBrowserPool(poolCfg(0)); err == nil {
		t.Fatal("expected error for zero browsers")
	}
}

func TestPoolStartStatsLeaseAndStop(t *testing.T) {
	var launches atomic.Int32
	p, err := NewBrowserPool(poolCfg(2), WithLauncher(func(ctx context.Context) (*Browser, error) {
		return fakeBrowser(int(100 + launches.Add(1))), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	if st := p.Stats(); st.Total != 2 || st.Restarting != 2 || st.Available != 0 {
		t.Fatalf("unstarted stats: %+v", st)
	}
	if _, err := p.Acquire(context.Background()); err == nil {
		t.Fatal("Acquire before Start should fail")
	}
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := p.Start(context.Background()); err != nil {
		t.Fatal("Start should be idempotent")
	}
	st := p.Stats()
	if st.Total != 2 || st.Available != 2 || st.Busy != 0 || st.Restarting != 0 {
		t.Fatalf("started stats: %+v", st)
	}
	for _, b := range st.Browsers {
		if b.State != "idle" || b.PID == nil || *b.PID == 0 || b.Jobs != 0 {
			t.Fatalf("unexpected browser stats: %+v", b)
		}
	}

	l1, err := p.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !l1.Alive() {
		t.Fatal("leased browser should be alive")
	}
	l2, err := p.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	if l, err := p.Acquire(ctx); err == nil || l != nil {
		t.Fatal("expected lease to block when all browsers busy")
	}
	cancel()
	st = p.Stats()
	if st.Busy != 2 || st.Available != 0 {
		t.Fatalf("busy stats: %+v", st)
	}
	l1.Release(false)
	l2.Release(false)
	st = p.Stats()
	if st.Available != 2 || st.Busy != 0 {
		t.Fatalf("released stats: %+v", st)
	}
	for _, b := range st.Browsers {
		if b.Jobs != 1 {
			t.Fatalf("job count not incremented: %+v", b)
		}
	}

	l3, err := p.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	pid := l3.Browser().PID()
	p.Stop()
	p.Stop() // idempotent
	if l3.Alive() {
		t.Fatal("Stop must quit leased browsers")
	}
	if _, err := p.Acquire(context.Background()); err == nil {
		t.Fatal("Acquire after Stop should fail")
	}
	st = p.Stats()
	if st.Total != 2 {
		t.Fatalf("stopped stats: %+v", st)
	}
	_ = pid
	if launches.Load() != 2 {
		t.Fatalf("unexpected relaunches: %d", launches.Load())
	}
}

func TestPoolPartialStartCleanup(t *testing.T) {
	var mu sync.Mutex
	var made []*Browser
	calls := 0
	p, err := NewBrowserPool(poolCfg(3), WithLauncher(func(ctx context.Context) (*Browser, error) {
		calls++
		if calls == 3 {
			return nil, errors.New("launch failed")
		}
		b := fakeBrowser(calls)
		mu.Lock()
		made = append(made, b)
		mu.Unlock()
		return b, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(context.Background()); err == nil {
		t.Fatal("expected start failure")
	}
	if len(made) != 2 {
		t.Fatalf("launched %d browsers", len(made))
	}
	for _, b := range made {
		if b.Alive() {
			t.Fatal("partially launched browser was not quit")
		}
	}
	if _, err := p.Acquire(context.Background()); err == nil {
		t.Fatal("pool must not run after partial start failure")
	}
	if err := p.Start(context.Background()); err == nil {
		t.Fatal("stopped pool must not restart")
	}
}

func TestPoolRecycleAndDirtyRestart(t *testing.T) {
	var launches atomic.Int32
	p, err := NewBrowserPool(poolCfg(1), WithMaxJobs(1), WithBackoff(time.Millisecond), WithLauncher(func(ctx context.Context) (*Browser, error) {
		return fakeBrowser(int(launches.Add(1))), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	l, _ := p.Acquire(context.Background())
	old := l.Browser()
	l.Release(false) // reaches max jobs -> recycle
	waitFor(t, time.Second, func() bool {
		return launches.Load() == 2 && p.Stats().Available == 1
	}, "browser was not recycled after max jobs")
	if old.Alive() {
		t.Fatal("old browser should be closed after recycle")
	}
	st := p.Stats()
	if st.Browsers[0].Jobs != 0 || *st.Browsers[0].PID != 2 {
		t.Fatalf("recycled slot not reset: %+v", st.Browsers[0])
	}

	l, _ = p.Acquire(context.Background())
	current := l.Browser()
	l.Release(true) // poisoned
	waitFor(t, time.Second, func() bool {
		return launches.Load() == 3 && p.Stats().Available == 1
	}, "poisoned browser was not restarted")
	if current.Alive() {
		t.Fatal("poisoned browser should be quit")
	}

	l, _ = p.Acquire(context.Background())
	current = l.Browser()
	current.MarkDirty()
	l.Release(false)
	waitFor(t, time.Second, func() bool {
		return launches.Load() == 4 && p.Stats().Available == 1
	}, "dirty browser was not restarted")
	if current.Alive() {
		t.Fatal("dirty browser should be quit")
	}
}

func TestPoolDeadBrowserAndStatsRestarting(t *testing.T) {
	secondLaunch := make(chan struct{})
	releaseSecond := make(chan struct{})
	var launches atomic.Int32
	p, err := NewBrowserPool(poolCfg(1), WithBackoff(time.Millisecond), WithLauncher(func(ctx context.Context) (*Browser, error) {
		n := launches.Add(1)
		if n == 2 {
			close(secondLaunch)
			<-releaseSecond
		}
		return fakeBrowser(int(n)), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	l, _ := p.Acquire(context.Background())
	b := l.Browser()
	// Simulate the process dying: close exit channel.
	close(b.exitCh)
	b.conn.Close()
	if l.Alive() {
		t.Fatal("dead browser reported alive")
	}
	l.Release(false)
	<-secondLaunch
	st := p.Stats()
	if st.Restarting != 1 || st.Available != 0 || st.Browsers[0].State != "restarting" || st.Browsers[0].PID != nil {
		t.Fatalf("stats during restart: %+v", st)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	if _, err := p.Acquire(ctx); err == nil {
		t.Fatal("must not lease restarting browser")
	}
	cancel()
	close(releaseSecond)
	waitFor(t, time.Second, func() bool { return p.Stats().Available == 1 }, "restart did not finish")
	st = p.Stats()
	if st.Restarting != 0 || st.Browsers[0].PID == nil || *st.Browsers[0].PID != 2 {
		t.Fatalf("stats after restart: %+v", st)
	}
}

func TestPoolBackoffInterruptedByStop(t *testing.T) {
	var launches atomic.Int32
	startedFailure := make(chan struct{})
	var once sync.Once
	p, err := NewBrowserPool(poolCfg(1), WithBackoff(5*time.Second, 5*time.Second), WithLauncher(func(ctx context.Context) (*Browser, error) {
		n := launches.Add(1)
		if n == 1 {
			return fakeBrowser(1), nil
		}
		once.Do(func() { close(startedFailure) })
		return nil, errors.New("cannot launch")
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	l, _ := p.Acquire(context.Background())
	l.Release(true)
	select {
	case <-startedFailure:
	case <-time.After(time.Second):
		t.Fatal("restart did not attempt launch")
	}
	waitFor(t, time.Second, func() bool { return p.Stats().Restarting == 1 }, "should be waiting in backoff")
	begin := time.Now()
	p.Stop()
	if d := time.Since(begin); d > 1500*time.Millisecond {
		t.Fatalf("Stop blocked on backoff for %v", d)
	}
	if launches.Load() != 2 {
		t.Fatalf("backoff should have been interrupted, launches=%d", launches.Load())
	}
}

func TestPoolRestartStopsAfterStop(t *testing.T) {
	// Launcher blocks until its context is cancelled by Stop.
	launchAttempt := make(chan struct{})
	p, err := NewBrowserPool(poolCfg(1), WithBackoff(time.Millisecond), WithLauncher(func(ctx context.Context) (*Browser, error) {
		if ctx.Value("first") != nil {
			return fakeBrowser(1), nil
		}
		select {
		case launchAttempt <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}))
	if err != nil {
		t.Fatal(err)
	}
	// Inline launcher variant: first call succeeds via launch count.
	var count atomic.Int32
	p.launcher = func(ctx context.Context) (*Browser, error) {
		if count.Add(1) == 1 {
			return fakeBrowser(1), nil
		}
		select {
		case launchAttempt <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	l, _ := p.Acquire(context.Background())
	l.Release(true)
	<-launchAttempt
	done := make(chan struct{})
	go func() { p.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Stop hung waiting for restart launcher context cancellation")
	}
	if p.Stats().Available != 0 {
		t.Fatal("stopped pool should not become available")
	}
}

func TestFindBrowserCloakBrowserSupport(t *testing.T) {
	t.Setenv("CLOAKBROWSER_BINARY_PATH", "")
	t.Setenv("CAMOUFOX_BINARY_PATH", "")
	t.Setenv("CAMOUFOX_EXECUTABLE", "")
	t.Setenv("CAMOUFOX_INSTALL_DIR", "")
	t.Setenv("CAMOUFOX_CACHE_DIR", t.TempDir())
	explicit := filepath.Join(t.TempDir(), "chromium")
	if err := os.WriteFile(explicit, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cache := t.TempDir()
	oldDir := filepath.Join(cache, "chromium-145.0.0.0-pro")
	newDir := filepath.Join(cache, "chromium-159.0.8154.58.1-pro")
	for _, dir := range []string{oldDir, newDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, cloakExecutableRel()), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CLOAKBROWSER_CACHE_DIR", cache)

	path, kind, err := FindBrowser("")
	if err != nil || path != filepath.Join(newDir, cloakExecutableRel()) || kind != browserKindCloak {
		t.Fatalf("cache detection = %q, %q, %v", path, kind, err)
	}
	path, kind, err = FindBrowser(explicit)
	if err != nil || path != explicit || kind != browserKindChromium {
		t.Fatalf("explicit detection = %q, %q, %v", path, kind, err)
	}
	if _, _, err := FindBrowser(filepath.Join(t.TempDir(), "missing")); err == nil || !strings.Contains(err.Error(), "CF_BROWSER_PATH does not exist") {
		t.Fatalf("missing explicit error = %v", err)
	}

	envBin := filepath.Join(t.TempDir(), "chrome")
	if err := os.WriteFile(envBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLOAKBROWSER_BINARY_PATH", envBin)
	path, kind, err = FindBrowser("")
	if err != nil || path != envBin || kind != browserKindCloak {
		t.Fatalf("CLOAKBROWSER_BINARY_PATH detection = %q, %q, %v", path, kind, err)
	}
	t.Setenv("CLOAKBROWSER_BINARY_PATH", filepath.Join(t.TempDir(), "absent"))
	if _, _, err := FindBrowser(""); err == nil || !strings.Contains(err.Error(), "CLOAKBROWSER_BINARY_PATH does not exist") {
		t.Fatalf("missing CLOAKBROWSER_BINARY_PATH error = %v", err)
	}

	cloakArgs := strings.Join(browserArgsForKind(browserKindCloak, "en-US"), "\n")
	if strings.Contains(cloakArgs, "host-resolver-rules") {
		t.Fatalf("cloak args should not include resolver rules: %s", cloakArgs)
	}
	for _, want := range []string{"--no-first-run", "--disable-dev-shm-usage", "--lang=en-US", "--accept-lang=en-US,en", "--force-webrtc-ip-handling-policy=disable_non_proxied_udp"} {
		if !strings.Contains(cloakArgs, want) {
			t.Errorf("cloak args missing %q", want)
		}
	}
}

func TestFindBrowserCamoufoxSupport(t *testing.T) {
	t.Setenv("CLOAKBROWSER_BINARY_PATH", "")
	t.Setenv("CAMOUFOX_BINARY_PATH", "")
	t.Setenv("CAMOUFOX_EXECUTABLE", "")
	t.Setenv("CAMOUFOX_INSTALL_DIR", "")
	cache := t.TempDir()
	exe := filepath.Join(cache, "camoufox-bin")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CAMOUFOX_CACHE_DIR", cache)
	path, kind, err := FindBrowser("")
	if err != nil || path != exe || kind != browserKindCamoufox {
		t.Fatalf("camoufox cache detection = %q, %q, %v", path, kind, err)
	}
	envExe := filepath.Join(t.TempDir(), "custom-camoucat")
	if err := os.WriteFile(envExe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CAMOUFOX_BINARY_PATH", envExe)
	path, kind, err = FindBrowser("")
	if err != nil || path != envExe || kind != browserKindCamoufox {
		t.Fatalf("camoufox env detection = %q, %q, %v", path, kind, err)
	}
	t.Setenv("CAMOUFOX_BINARY_PATH", filepath.Join(t.TempDir(), "missing"))
	if _, _, err := FindBrowser(""); err == nil || !strings.Contains(err.Error(), "CAMOUFOX_BINARY_PATH does not exist") {
		t.Fatalf("missing CAMOUFOX_BINARY_PATH error = %v", err)
	}
	if kind := detectBrowserKind("/home/user/.cache/camoufox/camoufox-bin"); kind != browserKindCamoufox {
		t.Fatalf("camoufox kind = %q", kind)
	}
	if kind := detectBrowserKind("/usr/lib/chromium-browser/chrome"); kind == browserKindCamoufox {
		t.Fatalf("chromium-browser misdetected as camoufox")
	}
}
