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
	"syscall"
	"time"
)

var braveDomains = []string{"brave.com", "bravesoftware.com", "brave.software"}

var braveCandidates = []string{
	"/Applications/Brave Browser.app/Contents/MacOS/Brave Browser",
	"/usr/bin/brave-browser",
	"/usr/bin/brave-browser-stable",
	"/opt/brave.com/brave/brave",
}

// FindBrave resolves the browser binary, preferring an explicit path.
func FindBrave(explicit string) (string, error) {
	if explicit != "" {
		if _, err := os.Stat(explicit); err != nil {
			return "", fmt.Errorf("CF_BROWSER_PATH does not exist: %s", explicit)
		}
		return explicit, nil
	}
	for _, p := range braveCandidates {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", errors.New("Brave browser not found; install it or set CF_BROWSER_PATH")
}

// browserArgs builds Chromium flags shared by every pooled browser.
func browserArgs(locale string) []string {
	rules := []string{}
	for _, d := range braveDomains {
		rules = append(rules, "MAP "+d+" ~NOTFOUND", "MAP *."+d+" ~NOTFOUND")
	}
	langList := strings.Replace(AcceptLanguage(locale), ";q=0.9", "", 1)
	return []string{
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-dev-shm-usage",
		"--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
		"--lang=" + locale,
		"--accept-lang=" + langList,
		"--host-resolver-rules=" + strings.Join(rules, ", "),
	}
}

// Browser is one Chromium process with an attached browser-level CDP connection.
type Browser struct {
	bin     string
	cfg     Config
	profile string
	cmd     *exec.Cmd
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
	bin, err := FindBrave(cfg.BrowserPath)
	if err != nil {
		return nil, err
	}
	profile, err := os.MkdirTemp("", "cfb-brave-*")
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
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		os.RemoveAll(profile)
		return nil, fmt.Errorf("launch browser: %w", err)
	}
	b := &Browser{bin: bin, cfg: cfg, profile: profile, cmd: cmd, pid: cmd.Process.Pid, exitCh: make(chan struct{})}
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

// Dirty reports whether a context failed to dispose cleanly.
func (b *Browser) Dirty() bool { return b.dirty.Load() }

// MarkDirty marks the browser for replacement after the current lease.
func (b *Browser) MarkDirty() { b.dirty.Store(true) }

// Alive reports whether the browser process and CDP connection are usable.
func (b *Browser) Alive() bool {
	if b == nil || b.conn == nil {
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
