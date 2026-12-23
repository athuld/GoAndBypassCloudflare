package goandbypasscloudflare

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	browserKindCamoufox = "camoufox"
	browserKindChromium = "chromium"
)

const defaultBrowserStartupTimeout = 45 * time.Second

func browserStartupTimeout(cfg Config) time.Duration {
	if cfg.BrowserStartupTimeout > 0 {
		return cfg.BrowserStartupTimeout
	}
	return defaultBrowserStartupTimeout
}

// FindBrowser resolves the browser executable and its kind. Camoufox is the
// default; an explicit path selects Chromium or another override.
func FindBrowser(explicit string) (string, string, error) {
	if explicit != "" {
		if _, err := os.Stat(explicit); err != nil {
			return "", "", fmt.Errorf("CF_BROWSER_PATH does not exist: %s", explicit)
		}
		return explicit, detectBrowserKind(explicit), nil
	}
	for _, envName := range []string{"CAMOUFOX_BINARY_PATH", "CAMOUFOX_EXECUTABLE", "CAMOUCAT_BINARY_PATH"} {
		if envPath := strings.TrimSpace(os.Getenv(envName)); envPath != "" {
			if _, err := os.Stat(envPath); err != nil {
				return "", "", fmt.Errorf("%s does not exist: %s", envName, envPath)
			}
			return envPath, browserKindCamoufox, nil
		}
	}
	if p := findCamoufoxInCache(); p != "" {
		return p, browserKindCamoufox, nil
	}
	for _, p := range camoufoxCandidates() {
		if fileExists(p) {
			return p, browserKindCamoufox, nil
		}
	}
	return "", "", errors.New("Camoufox not found; install it, set CF_BROWSER_PATH or CAMOUFOX_BINARY_PATH")
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func detectBrowserKind(path string) string {
	if isCamoufoxKind(path) {
		return browserKindCamoufox
	}
	return browserKindChromium
}

// browserArgs builds flags for Chromium-family fallback browsers.
func browserArgs(locale string) []string {
	langList := strings.Replace(AcceptLanguage(locale), ";q=0.9", "", 1)
	return []string{
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-blink-features=AutomationControlled",
		"--disable-dev-shm-usage",
		"--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
		"--lang=" + locale,
		"--accept-lang=" + langList,
	}
}

// Browser is one browser process with an attached browser-level CDP connection.
type Browser struct {
	bin     string
	cfg     Config
	profile string
	kind    string
	cmd     *exec.Cmd
	bridge  *camoufoxBridge
	pid     int
	conn    *cdpConn
	UA      string
	exitCh  chan struct{}
	dirty   atomic.Bool
	quit    sync.Once
	waitErr atomic.Value

	suspendMu sync.Mutex
	suspended bool
}

// LaunchBrowser starts a browser with a fresh temporary profile. Browsers
// always launch headless so library users never open a GUI window.
func LaunchBrowser(ctx context.Context, cfg Config) (*Browser, error) {
	cfg.Headless = true
	b, err := launchBrowserOnce(ctx, cfg, "")
	if err != nil {
		return nil, err
	}
	if cfg.Headless && strings.Contains(b.UA, "HeadlessChrome") {
		fixed := strings.Replace(b.UA, "HeadlessChrome", "Chrome", 1)
		b.Quit()
		return launchBrowserOnce(ctx, cfg, fixed)
	}
	return b, nil
}

func launchBrowserOnce(ctx context.Context, cfg Config, uaOverride string) (*Browser, error) {
	bin, kind, err := FindBrowser(cfg.BrowserPath)
	if err != nil {
		return nil, err
	}
	if kind == browserKindCamoufox {
		return launchCamoufoxBrowser(ctx, cfg, bin)
	}
	profile, err := os.MkdirTemp("", "cfb-browser-*")
	if err != nil {
		return nil, err
	}
	args := browserArgs(cfg.Locale)
	args = append(args, "--remote-debugging-port=0", "--user-data-dir="+profile)
	if cfg.Headless {
		args = append(args, "--headless=new")
	}
	if cfg.BrowserNoSandbox || os.Geteuid() == 0 {
		args = append(args, "--no-sandbox")
	}
	if uaOverride != "" {
		args = append(args, "--user-agent="+uaOverride)
	}
	args = append(args, "about:blank")

	cmd := exec.Command(bin, args...)
	cmd.Stdout, cmd.Stderr = nil, nil
	configureProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		os.RemoveAll(profile)
		return nil, fmt.Errorf("launch browser: %w", err)
	}
	b := &Browser{bin: bin, kind: kind, cfg: cfg, profile: profile, cmd: cmd, pid: cmd.Process.Pid, exitCh: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		if err != nil {
			b.waitErr.Store(err)
		}
		close(b.exitCh)
	}()

	wsURL, err := waitDevTools(ctx, profile, b.exitCh, browserStartupTimeout(cfg))
	if err != nil {
		b.Quit()
		return nil, err
	}
	conn, err := dialCDP(wsURL, 15*time.Second)
	if err != nil {
		b.Quit()
		return nil, fmt.Errorf("connect browser CDP: %w", err)
	}
	b.conn = conn
	var ver struct {
		UserAgent string `json:"userAgent"`
	}
	if err := conn.Call("", "Browser.getVersion", nil, &ver); err != nil {
		b.Quit()
		return nil, err
	}
	b.UA = ver.UserAgent
	if uaOverride != "" {
		b.UA = uaOverride
	}
	return b, nil
}

func launchCamoufoxBrowser(ctx context.Context, cfg Config, bin string) (*Browser, error) {
	var lastErr error
	for attempt := 1; attempt <= 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		b, err := launchCamoufoxBrowserOnce(ctx, cfg, bin)
		if err == nil {
			return b, nil
		}
		lastErr = err
		if attempt == 2 || ctx.Err() != nil || !retryableCamoufoxLaunchError(err) {
			break
		}
		resolveLogger(cfg).Warn("camoufox launch failed; retrying", "attempt", attempt, "error", safeErrorForLog(err))
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, lastErr
}

func retryableCamoufoxLaunchError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "enable camoufox browser domain") ||
		strings.Contains(msg, "connect camoufox cdp bridge") ||
		strings.Contains(msg, "camoufox bridge did not start") ||
		strings.Contains(msg, "start camoufox")
}

func launchCamoufoxBrowserOnce(ctx context.Context, cfg Config, bin string) (*Browser, error) {
	profile, err := os.MkdirTemp("", "cfb-camoufox-*")
	if err != nil {
		return nil, err
	}
	br, wsURL, err := startCamoufoxBridge(ctx, bin, profile, cfg)
	if err != nil {
		os.RemoveAll(profile)
		return nil, err
	}
	conn, err := dialCDP(wsURL, 15*time.Second)
	if err != nil {
		br.Stop()
		os.RemoveAll(profile)
		return nil, fmt.Errorf("connect camoufox CDP bridge: %w", err)
	}
	b := &Browser{
		bin:     bin,
		kind:    browserKindCamoufox,
		cfg:     cfg,
		profile: profile,
		pid:     br.PID(),
		conn:    conn,
		bridge:  br,
		exitCh:  make(chan struct{}),
	}
	var ver struct {
		UserAgent string `json:"userAgent"`
	}
	if err := conn.Call("", "Browser.getVersion", nil, &ver); err != nil {
		b.Quit()
		return nil, fmt.Errorf("get camoufox version: %w", err)
	}
	b.UA = ver.UserAgent
	return b, nil
}

func waitDevTools(ctx context.Context, profile string, exitCh <-chan struct{}, timeout time.Duration) (string, error) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	portFile := filepath.Join(profile, "DevToolsActivePort")
	for {
		if data, err := os.ReadFile(portFile); err == nil {
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			if len(lines) >= 2 {
				if _, err := strconv.Atoi(strings.TrimSpace(lines[0])); err == nil {
					return "ws://127.0.0.1:" + strings.TrimSpace(lines[0]) + strings.TrimSpace(lines[1]), nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-exitCh:
			return "", errors.New("browser exited before DevTools became ready")
		case <-deadline.C:
			return "", errors.New("timed out waiting for browser DevTools port")
		case <-ticker.C:
		}
	}
}

// PID returns the browser process id.
func (b *Browser) PID() int { return b.pid }

// browserProcessTree returns the browser process and its descendants in BFS
// order. Platform helpers read the process table directly so suspension and
// shutdown include browser helper processes.
func (b *Browser) browserProcessTree() []int {
	if b == nil || b.pid <= 1 || b.kind == "" || (b.cmd == nil && b.bridge == nil) {
		return nil
	}
	children := processChildren()
	seen := map[int]bool{}
	order := make([]int, 0, 8)
	queue := []int{b.pid}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		if seen[pid] {
			continue
		}
		seen[pid] = true
		order = append(order, pid)
		for _, child := range children[pid] {
			if !seen[child] {
				queue = append(queue, child)
			}
		}
	}
	return order
}

// Suspend freezes the browser and all of its helper processes while the pool
// holds it idle. Resuming on Acquire keeps idle CPU near zero without tearing
// down the warm process tree.
func (b *Browser) Suspend() {
	if b == nil {
		return
	}
	b.suspendMu.Lock()
	defer b.suspendMu.Unlock()
	if b.suspended {
		return
	}
	pids := b.browserProcessTree()
	if len(pids) == 0 {
		return
	}
	for _, pid := range pids {
		_ = suspendProcess(pid)
	}
	b.suspended = true
}

// Resume continues a browser suspended by Suspend.
func (b *Browser) Resume() {
	if b == nil {
		return
	}
	b.suspendMu.Lock()
	defer b.suspendMu.Unlock()
	if !b.suspended {
		return
	}
	for _, pid := range b.browserProcessTree() {
		_ = resumeProcess(pid)
	}
	b.suspended = false
}

// Kind reports the detected browser family: camoufox or chromium.
func (b *Browser) Kind() string {
	if b == nil {
		return ""
	}
	return b.kind
}

// Path returns the browser executable path.
func (b *Browser) Path() string {
	if b == nil {
		return ""
	}
	return b.bin
}

// Dirty reports whether a context failed to dispose cleanly.
func (b *Browser) Dirty() bool { return b.dirty.Load() }

// MarkDirty marks the browser for replacement after the current lease.
func (b *Browser) MarkDirty() { b.dirty.Store(true) }

// Alive reports whether the browser process and CDP connection are usable.
func (b *Browser) Alive() bool {
	if b == nil || b.conn == nil {
		return false
	}
	if b.bridge != nil && !b.bridge.Alive() {
		return false
	}
	select {
	case <-b.exitCh:
		return false
	default:
	}
	select {
	case <-b.conn.closed:
		return false
	default:
		return true
	}
}

// Quit closes the browser, kills its process group and removes the profile.
func (b *Browser) Quit() {
	if b == nil {
		return
	}
	b.quit.Do(func() {
		b.Resume()
		if b.bridge != nil {
			if b.conn != nil {
				_ = b.conn.Close()
			}
			b.bridge.Stop()
			if b.profile != "" {
				_ = os.RemoveAll(b.profile)
			}
			return
		}
		if b.conn != nil {
			if b.conn.ws != nil {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				_ = b.conn.CallCtx(ctx, "", "Browser.close", nil, nil)
				cancel()
			}
			b.conn.Close()
		}
		if b.cmd != nil {
			select {
			case <-b.exitCh:
			case <-time.After(3 * time.Second):
				if b.pid > 0 {
					_ = terminateProcessGroup(b.pid)
				}
				select {
				case <-b.exitCh:
				case <-time.After(2 * time.Second):
				}
			}
			if b.pid > 0 {
				_ = terminateProcessGroup(b.pid)
			}
		}
		if b.profile != "" {
			_ = os.RemoveAll(b.profile)
		}
	})
}
