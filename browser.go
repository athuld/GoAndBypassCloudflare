package goandbypasscloudflare

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	browserKindCloak    = "cloakbrowser"
	browserKindCamoufox = "camoufox"
	browserKindChromium = "chromium"
)

// FindBrowser resolves the browser executable and its kind. Camoufox is the
// default; explicit environment variables and CloakBrowser remain optional
// overrides.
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
	if envPath := strings.TrimSpace(os.Getenv("CLOAKBROWSER_BINARY_PATH")); envPath != "" {
		if _, err := os.Stat(envPath); err != nil {
			return "", "", fmt.Errorf("CLOAKBROWSER_BINARY_PATH does not exist: %s", envPath)
		}
		return envPath, browserKindCloak, nil
	}
	if p := findCloakBrowserInCache(); p != "" {
		return p, browserKindCloak, nil
	}
	for _, p := range camoufoxCandidates() {
		if fileExists(p) {
			return p, browserKindCamoufox, nil
		}
	}
	return "", "", errors.New("Camoufox not found; install it, set CF_BROWSER_PATH or CAMOUFOX_BINARY_PATH")
}

func cloakCacheDir() string {
	if custom := strings.TrimSpace(os.Getenv("CLOAKBROWSER_CACHE_DIR")); custom != "" {
		return custom
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".cloakbrowser")
}

func cloakExecutableRel() string {
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join("Chromium.app", "Contents", "MacOS", "Chromium")
	case "windows":
		return "chrome.exe"
	default:
		return "chrome"
	}
}

func isCloakVersionDir(name string) bool {
	if !strings.HasPrefix(name, "chromium-") {
		return false
	}
	rest := name[len("chromium-"):]
	return len(rest) > 0 && rest[0] >= '0' && rest[0] <= '9'
}

func versionNumbers(name string) []int {
	var parts []int
	current := 0
	inNumber := false
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= '0' && c <= '9' {
			current = current*10 + int(c-'0')
			inNumber = true
		} else if inNumber {
			parts = append(parts, current)
			current = 0
			inNumber = false
		}
	}
	if inNumber {
		parts = append(parts, current)
	}
	return parts
}

func compareVersions(a, b []int) int {
	n := len(a)
	if len(b) > n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		av, bv := 0, 0
		if i < len(a) {
			av = a[i]
		}
		if i < len(b) {
			bv = b[i]
		}
		if av != bv {
			if av > bv {
				return 1
			}
			return -1
		}
	}
	return 0
}

func findCloakBrowserInCache() string {
	dir := cloakCacheDir()
	if dir == "" {
		return ""
	}
	rel := cloakExecutableRel()
	var candidates []string
	if rootExe := filepath.Join(dir, rel); fileExists(rootExe) {
		candidates = append(candidates, rootExe)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if !entry.IsDir() || !isCloakVersionDir(entry.Name()) {
			continue
		}
		exe := filepath.Join(dir, entry.Name(), rel)
		if fileExists(exe) {
			candidates = append(candidates, exe)
		}
	}
	if len(candidates) == 0 {
		return ""
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		vi := versionNumbers(filepath.Base(filepath.Dir(candidates[i])))
		if filepath.Base(filepath.Dir(candidates[i])) == "." {
			vi = versionNumbers(filepath.Base(candidates[i]))
		}
		// Compare the directory name for nested builds; fall back to full path.
		di := filepath.Base(filepath.Dir(candidates[i]))
		dj := filepath.Base(filepath.Dir(candidates[j]))
		if isCloakVersionDir(di) && isCloakVersionDir(dj) {
			return compareVersions(vi, versionNumbers(dj)) > 0
		}
		return candidates[i] > candidates[j]
	})
	return candidates[0]
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func detectBrowserKind(path string) string {
	normalized := strings.ReplaceAll(filepath.Clean(path), "\\", "/")
	if envPath := strings.TrimSpace(os.Getenv("CLOAKBROWSER_BINARY_PATH")); envPath != "" {
		if filepath.Clean(envPath) == filepath.Clean(path) {
			return browserKindCloak
		}
	}
	if isCamoufoxKind(path) {
		return browserKindCamoufox
	}
	for _, part := range strings.Split(normalized, "/") {
		partLower := strings.ToLower(part)
		if partLower == ".cloakbrowser" || strings.HasPrefix(partLower, "cloakbrowser") || isCloakVersionDir(partLower) || strings.HasPrefix(partLower, "fingerprint-chromium") {
			return browserKindCloak
		}
	}
	return browserKindChromium
}

// browserArgs builds flags for Chromium-family fallback browsers.
func browserArgs(locale string) []string {
	return browserArgsForKind(browserKindChromium, locale)
}

func browserArgsForKind(_, locale string) []string {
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
}

// LaunchBrowser starts a browser with a fresh temporary profile.
func LaunchBrowser(ctx context.Context, cfg Config) (*Browser, error) {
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
	args := browserArgsForKind(kind, cfg.Locale)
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
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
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

	wsURL, err := waitDevTools(ctx, profile, b.exitCh, 30*time.Second)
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
	profile, err := os.MkdirTemp("", "cfb-camoufox-*")
	if err != nil {
		return nil, err
	}
	br, wsURL, err := startCamoufoxBridge(bin, profile, cfg)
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
		return nil, err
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

// Kind reports the detected browser family: camoufox, cloakbrowser, or chromium.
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
					_ = syscall.Kill(-b.pid, syscall.SIGKILL)
				}
				select {
				case <-b.exitCh:
				case <-time.After(2 * time.Second):
				}
			}
			if b.pid > 0 {
				_ = syscall.Kill(-b.pid, syscall.SIGKILL)
			}
		}
		if b.profile != "" {
			_ = os.RemoveAll(b.profile)
		}
	})
}
