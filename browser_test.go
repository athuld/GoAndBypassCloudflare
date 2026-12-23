package goandbypasscloudflare

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBrowserNilAndStateMethods(t *testing.T) {
	var nilBrowser *Browser
	if nilBrowser.Kind() != "" || nilBrowser.Path() != "" {
		t.Fatal("nil browser metadata should be empty")
	}
	nilBrowser.Suspend()
	nilBrowser.Resume()
	nilBrowser.Quit()

	b := &Browser{bin: "/usr/bin/chrome", kind: browserKindChromium, pid: 123, conn: &cdpConn{closed: make(chan struct{})}, exitCh: make(chan struct{}), UA: "UA"}
	if b.PID() != 123 || b.Kind() != browserKindChromium || b.Path() != "/usr/bin/chrome" {
		t.Fatalf("browser metadata = pid:%d kind:%q path:%q", b.PID(), b.Kind(), b.Path())
	}
	if b.Dirty() {
		t.Fatal("fresh browser should not be dirty")
	}
	b.MarkDirty()
	if !b.Dirty() {
		t.Fatal("MarkDirty did not persist")
	}
	if !b.Alive() {
		t.Fatal("live fake browser reported dead")
	}
	close(b.exitCh)
	if b.Alive() {
		t.Fatal("browser with closed exit channel should be dead")
	}

	b2 := &Browser{conn: &cdpConn{closed: make(chan struct{})}, exitCh: make(chan struct{})}
	if !b2.Alive() {
		t.Fatal("browser with open conn should be alive")
	}
	_ = b2.conn.Close()
	if b2.Alive() {
		t.Fatal("browser with closed CDP conn should be dead")
	}
	if (&Browser{}).Alive() {
		t.Fatal("browser without conn should be dead")
	}
	bridgeBrowser := &Browser{conn: &cdpConn{closed: make(chan struct{})}, exitCh: make(chan struct{}), bridge: &camoufoxBridge{}}
	if bridgeBrowser.Alive() {
		t.Fatal("browser with dead bridge should be dead")
	}
	// Suspend/Resume toggle the suspended flag safely for fake process trees.
	b3 := fakeBrowser(1)
	b3.Suspend()
	b3.Suspend()
	b3.Resume()
	b3.Resume()
	b3.Quit()
	b3.Quit()
}

func TestWaitDevToolsScenarios(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	portFile := filepath.Join(dir, "DevToolsActivePort")
	if err := os.WriteFile(portFile, []byte("9222\n/devtools/browser/abc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := waitDevTools(ctx, dir, make(chan struct{}), time.Second)
	if err != nil || ws != "ws://127.0.0.1:9222/devtools/browser/abc" {
		t.Fatalf("waitDevTools success = %q, %v", ws, err)
	}

	badDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(badDir, "DevToolsActivePort"), []byte("notaport\n/x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := waitDevTools(ctx, badDir, make(chan struct{}), 30*time.Millisecond); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("waitDevTools invalid port = %v", err)
	}
	exited := make(chan struct{})
	close(exited)
	if _, err := waitDevTools(ctx, t.TempDir(), exited, time.Second); err == nil || !strings.Contains(err.Error(), "exited") {
		t.Fatalf("waitDevTools exited = %v", err)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := waitDevTools(cancelCtx, t.TempDir(), make(chan struct{}), time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("waitDevTools canceled = %v", err)
	}
}

func TestBrowserResolutionAndLaunchErrors(t *testing.T) {
	dir := t.TempDir()
	if fileExists(dir) {
		t.Fatal("directory should not count as executable file")
	}
	file := filepath.Join(dir, "browser")
	if err := os.WriteFile(file, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !fileExists(file) {
		t.Fatal("regular file should exist")
	}
	if fileExists(filepath.Join(dir, "missing")) {
		t.Fatal("missing file should not exist")
	}
	cfg := DefaultConfig()
	cfg.BrowserPath = filepath.Join(dir, "missing-browser")
	if _, err := LaunchBrowser(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "CF_BROWSER_PATH does not exist") {
		t.Fatalf("LaunchBrowser missing path = %v", err)
	}
	if _, err := launchBrowserOnce(context.Background(), cfg, ""); err == nil {
		t.Fatal("launchBrowserOnce should fail for missing browser")
	}
	// Explicit environment overrides are validated before attempting launch.
	t.Setenv("CAMOUFOX_BINARY_PATH", filepath.Join(dir, "no-camoufox"))
	if _, _, err := FindBrowser(""); err == nil || !strings.Contains(err.Error(), "CAMOUFOX_BINARY_PATH does not exist") {
		t.Fatalf("FindBrowser missing env override = %v", err)
	}
	if !isCamoufoxKind(filepath.Join(dir, "Camoufox.app", "Contents", "MacOS", "camoufox")) {
		t.Fatal("camoufox bundle path not detected")
	}
	if isCamoufoxKind(filepath.Join(dir, "chromium", "chrome")) {
		t.Fatal("chromium path misdetected as camoufox")
	}
}

func writeExecutable(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func fakeBrowserScript(port int, dialPath string) string {
	return "#!/bin/sh\n" +
		"for arg in \"$@\"; do\n" +
		"  case \"$arg\" in --user-data-dir=*) dir=\"${arg#--user-data-dir=}\";; esac\n" +
		"done\n" +
		"if [ -n \"$dir\" ]; then\n" +
		"  printf '%s\\n%s\\n' '" + strconv.Itoa(port) + "' '" + dialPath + "' > \"$dir/DevToolsActivePort\"\n" +
		"fi\n" +
		"sleep 0.3\n" +
		"exit 0\n"
}

func fakeCDPServerForBrowser(t *testing.T, uaFirst, uaNext string) (*fakeCDPServer, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := newFakeCDPServer(t, func(req fakeCDPRequest) fakeCDPResult {
		if req.Method == "Browser.getVersion" {
			n := calls.Add(1)
			ua := uaNext
			if n == 1 {
				ua = uaFirst
			}
			return fakeCDPResult{Result: map[string]any{"userAgent": ua}}
		}
		return fakeCDPResult{}
	})
	return srv, &calls
}

func TestLaunchBrowserChromiumLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake browser requires a Unix shell")
	}
	ctx := context.Background()
	dir := t.TempDir()
	srv, calls := fakeCDPServerForBrowser(t, "Mozilla/5.0 Chrome/120.0.0.0", "Mozilla/5.0 Chrome/120.0.0.0")
	port := srv.server.Listener.Addr().(*net.TCPAddr).Port
	bin := writeExecutable(t, dir, "fake-chromium", fakeBrowserScript(port, "/devtools/browser/fake"))
	cfg := DefaultConfig()
	cfg.BrowserPath = bin
	cfg.Locale = "en-US"
	b, err := LaunchBrowser(ctx, cfg)
	if err != nil {
		t.Fatalf("LaunchBrowser: %v", err)
	}
	if b.Kind() != browserKindChromium || b.Path() != bin || b.UA != "Mozilla/5.0 Chrome/120.0.0.0" || b.PID() <= 0 {
		t.Fatalf("launched browser = kind:%q path:%q ua:%q pid:%d", b.Kind(), b.Path(), b.UA, b.PID())
	}
	if calls.Load() != 1 {
		t.Fatalf("Browser.getVersion calls = %d", calls.Load())
	}
	if b.profile == "" {
		t.Fatal("browser profile path not set")
	}
	profile := b.profile
	b.Suspend()
	b.Resume()
	b.Quit()
	b.Quit()
	if _, err := os.Stat(profile); !os.IsNotExist(err) {
		t.Fatalf("profile was not removed after Quit: %v", err)
	}

	// HeadlessChrome UA is retried once with an overridden non-headless UA.
	srv2, calls2 := fakeCDPServerForBrowser(t, "Mozilla/5.0 HeadlessChrome/120.0.0.0", "Mozilla/5.0 Chrome/120.0.0.0")
	port2 := srv2.server.Listener.Addr().(*net.TCPAddr).Port
	bin2 := writeExecutable(t, dir, "fake-chromium-headless", fakeBrowserScript(port2, "/devtools/browser/fake2"))
	cfg2 := DefaultConfig()
	cfg2.BrowserPath = bin2
	b2, err := LaunchBrowser(ctx, cfg2)
	if err != nil {
		t.Fatalf("LaunchBrowser retry: %v", err)
	}
	if strings.Contains(b2.UA, "HeadlessChrome") || b2.UA != "Mozilla/5.0 Chrome/120.0.0.0" {
		t.Fatalf("retried UA = %q", b2.UA)
	}
	if calls2.Load() != 2 {
		t.Fatalf("expected 2 getVersion calls for retry, got %d", calls2.Load())
	}
	b2.Quit()
}

func TestLaunchBrowserErrorPaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake browser requires a Unix shell")
	}
	ctx := context.Background()
	dir := t.TempDir()

	// Process exits before writing DevToolsActivePort.
	exits := writeExecutable(t, dir, "fake-chromium-exit", "#!/bin/sh\nexit 1\n")
	cfg := DefaultConfig()
	cfg.BrowserPath = exits
	if _, err := LaunchBrowser(ctx, cfg); err == nil || !strings.Contains(err.Error(), "exited before DevTools") {
		t.Fatalf("early exit error = %v", err)
	}

	// Non-executable file fails cmd.Start.
	nonExec := filepath.Join(dir, "not-executable")
	if err := os.WriteFile(nonExec, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.BrowserPath = nonExec
	if _, err := LaunchBrowser(ctx, cfg); err == nil || !strings.Contains(err.Error(), "launch browser") {
		t.Fatalf("non-executable error = %v", err)
	}

	// Dial failure when the advertised DevTools port is closed.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	badDial := writeExecutable(t, dir, "fake-chromium-baddial", fakeBrowserScript(closedPort, "/devtools/browser/fake"))
	cfg.BrowserPath = badDial
	if _, err := LaunchBrowser(ctx, cfg); err == nil || !strings.Contains(err.Error(), "connect browser CDP") {
		t.Fatalf("dial error = %v", err)
	}

}

func TestLaunchBrowserGetVersionErrorAndCamoufoxFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake browser requires a Unix shell")
	}
	dir := t.TempDir()
	srv := newFakeCDPServer(t, func(req fakeCDPRequest) fakeCDPResult {
		if req.Method == "Browser.getVersion" {
			return fakeCDPResult{Error: &cdpError{Code: -32000, Message: "version failed"}}
		}
		return fakeCDPResult{}
	})
	port := srv.server.Listener.Addr().(*net.TCPAddr).Port
	bin := writeExecutable(t, dir, "fake-chromium-version", fakeBrowserScript(port, "/devtools/browser/fake"))
	cfg := DefaultConfig()
	cfg.BrowserPath = bin
	if _, err := LaunchBrowser(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "version failed") {
		t.Fatalf("getVersion error = %v", err)
	}

	// A failing Camoufox-named binary exercises the bridge launch error path.
	camo := writeExecutable(t, dir, "camoufox-bin", "#!/bin/sh\nexit 1\n")
	cfg.BrowserPath = camo
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := LaunchBrowser(ctx, cfg); err == nil {
		t.Fatal("fake camoufox binary should fail to launch")
	}
}

func TestCamoufoxEnableTimeoutRetriesAndCleansUp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake browser requires a Unix shell")
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "attempts")
	bin := writeExecutable(t, dir, "camoufox-bin", "#!/bin/sh\necho x >> '"+marker+"'\nexec sleep 10\n")
	cfg := DefaultConfig()
	cfg.BrowserPath = bin
	cfg.BrowserStartupTimeout = 50 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	start := time.Now()
	_, err := LaunchBrowser(ctx, cfg)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "enable camoufox browser domain") || !strings.Contains(err.Error(), "context deadline exceeded") {
		t.Fatalf("expected enable timeout, got %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("timed-out launch cleanup blocked for %v", elapsed)
	}
	raw, readErr := os.ReadFile(marker)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if attempts := strings.Count(string(raw), "x"); attempts != 2 {
		t.Fatalf("launch attempts = %d, want 2", attempts)
	}
}

func TestRetryableCamoufoxLaunchError(t *testing.T) {
	if retryableCamoufoxLaunchError(nil) {
		t.Fatal("nil error should not be retryable")
	}
	for _, msg := range []string{
		"enable camoufox browser domain: call Browser.enable: context deadline exceeded",
		"connect camoufox cdp bridge: dial failed",
		"camoufox bridge did not start: timeout",
		"start camoufox: fork failed",
	} {
		if !retryableCamoufoxLaunchError(errors.New(msg)) {
			t.Errorf("expected retryable: %q", msg)
		}
	}
	for _, msg := range []string{"write camoufox startup prefs: denied", "browser not found", "other"} {
		if retryableCamoufoxLaunchError(errors.New(msg)) {
			t.Errorf("expected non-retryable: %q", msg)
		}
	}
}
