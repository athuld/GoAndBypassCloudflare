package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-runewidth"

	cf "github.com/athuld/GoAndBypassCloudflare"
)

func dashboardTestKey(s string) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
}

func writeDashboardEvents(t *testing.T, path string, events []cf.DashboardEvent) {
	t.Helper()
	var b strings.Builder
	for _, event := range events {
		raw, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func appendDashboardEvent(t *testing.T, path string, event cf.DashboardEvent) {
	t.Helper()
	raw, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(append(raw, '\n')); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func newDashboardTestModel(t *testing.T, now time.Time, events []cf.DashboardEvent) (*dashboardModel, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "dashboard.jsonl")
	writeDashboardEvents(t, path, events)
	m := newDashboardModel(dashboardCLIConfig{
		HistoryFile: path, ServerURL: "", RangeIndex: 1, Refresh: time.Second,
	})
	m.color = false
	m.nowFn = func() time.Time { return now }
	m.pollAndRefresh()
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	return m, path
}

func dashboardTestEvents(now time.Time) []cf.DashboardEvent {
	return []cf.DashboardEvent{
		{
			TimestampUnixMS: now.Add(-2 * time.Minute).UnixMilli(),
			RequestID:       "one", Method: "POST", Source: "flaresolverr", Command: "request.get",
			URL: "https://example.com/api/one", Domain: "example.com", Status: 200,
			CacheStatus: cf.DashboardCacheHit, CacheSource: "response", DurationMS: 1200, Bytes: 100,
			Success: true, Category: cf.DashboardCategorySuccess,
		},
		{
			TimestampUnixMS: now.Add(-time.Minute).UnixMilli(),
			RequestID:       "two", Method: "GET", Source: "html",
			URL: "https://example.org/private/two?token=%2A%2A%2A", Domain: "example.org", Status: 500,
			CacheStatus: cf.DashboardCacheMiss, DurationMS: 3000, Bytes: 200,
			Success: false, Category: cf.DashboardCategoryInternal, Severity: cf.DashboardSeverityError,
		},
		{
			TimestampUnixMS: now.Add(-30 * time.Second).UnixMilli(),
			RequestID:       "three", Method: "GET", Source: "mirror",
			URL: "https://example.net/three/path", Domain: "example.net", Status: 403,
			CacheStatus: cf.DashboardCacheMiss, DurationMS: 500, Bytes: 50,
			Success: false, Category: cf.DashboardCategoryBlocked, Severity: cf.DashboardSeverityError,
		},
	}
}

func TestParseDashboardArgs(t *testing.T) {
	t.Setenv("CF_DASHBOARD_HISTORY_FILE", "/tmp/env-history.jsonl")
	t.Setenv("CF_DASHBOARD_URL", "http://127.0.0.1:9999")
	t.Setenv("CF_DASHBOARD_RANGE", "7d")
	t.Setenv("CF_AUTH_TOKEN", "env-token")

	cfg, err := parseDashboardArgs(nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HistoryFile != "/tmp/env-history.jsonl" || cfg.ServerURL != "http://127.0.0.1:9999" ||
		cfg.RangeIndex != 3 || cfg.AuthToken != "env-token" || cfg.Refresh != 750*time.Millisecond {
		t.Fatalf("environment defaults = %+v", cfg)
	}

	cfg, err = parseDashboardArgs([]string{
		"--history-file", "/tmp/custom.jsonl", "--url", "", "--auth-token", "flag-token",
		"--range", "24h", "--refresh", "250ms",
	}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HistoryFile != "/tmp/custom.jsonl" || cfg.ServerURL != "" || cfg.AuthToken != "flag-token" ||
		cfg.RangeIndex != 2 || cfg.Refresh != 250*time.Millisecond {
		t.Fatalf("flag overrides = %+v", cfg)
	}

	cfg, err = parseDashboardArgs([]string{"--history-file", ""}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HistoryFile != "dashboard-history.jsonl" {
		t.Fatalf("empty history fallback = %q", cfg.HistoryFile)
	}
	for _, args := range [][]string{
		{"--range", "3h"},
		{"--refresh", "10ms"},
		{"extra"},
	} {
		if _, err := parseDashboardArgs(args, io.Discard); err == nil {
			t.Errorf("parseDashboardArgs(%v) should fail", args)
		}
	}
	if _, err := parseDashboardArgs([]string{"--help"}, io.Discard); err == nil {
		t.Fatal("--help should return flag.ErrHelp")
	}
}

func TestDashboardModelViewNavigationAndHelp(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	model, _ := newDashboardTestModel(t, now, dashboardTestEvents(now))
	view := model.View()
	for _, text := range []string{
		"GoAndBypassCloudflare request dashboard", "range 1h", "LIVE", "focus Overview",
		"Overview", "Runtime", "Activity timeline", "Sources", "Failure causes",
		"Status codes", "Domains", "Commands", "Recent failures", "Recent requests",
		"Requests", "3", "Success rate", "33.3% (1/3)", "Failures", "2",
		"h/l ←/→ left/right", "j/k ↑/↓ up/down", "Enter rows: timeline/requests",
		"1-5 range (15m 1h 24h 7d 30d)", "p/space pause", "r refresh", "q/ctrl+c quit",
		"example.com", "request.get", "flaresolverr", "500", "403",
		"█", "░", "▓", "Graph", "Cache", "HIT", "MISS",
	} {
		if !strings.Contains(view, text) {
			t.Errorf("view missing %q:\n%s", text, view)
		}
	}
	if strings.Contains(view, "> Requests") || strings.Contains(view, "Overview · rows") {
		t.Fatalf("row selection should not be active before Enter:\n%s", view)
	}
	lines := strings.Split(view, "\n")
	if len(lines) != 40 {
		t.Fatalf("view height = %d, want 40", len(lines))
	}
	for i, line := range lines {
		if width := runewidth.StringWidth(line); width > 120 {
			t.Errorf("line %d width = %d > 120: %q", i, width, line)
		}
	}
	footer := lines[len(lines)-2] + " " + lines[len(lines)-1]
	for _, key := range []string{"h/l", "j/k", "Enter", "1-5 range", "p/space pause", "r refresh", "q/ctrl+c quit"} {
		if !strings.Contains(footer, key) {
			t.Fatalf("help menu missing %q at bottom: %q / %q", key, lines[len(lines)-2], lines[len(lines)-1])
		}
	}
	if !strings.Contains(lines[len(lines)-1], "q/ctrl+c quit") {
		t.Fatalf("help menu is not at the bottom: %q / %q", lines[len(lines)-2], lines[len(lines)-1])
	}

	// Spatial section navigation: h=left, l=right, j=down, k=up.
	model.Update(dashboardTestKey("h"))
	model.Update(dashboardTestKey("k"))
	if model.focus != sectionOverview {
		t.Fatalf("left/up at top-left focus = %d, want 0", model.focus)
	}
	model.Update(dashboardTestKey("l"))
	if model.focus != sectionRuntime {
		t.Fatalf("l focus = %d, want 1", model.focus)
	}
	model.Update(dashboardTestKey("l"))
	if model.focus != sectionRuntime {
		t.Fatalf("right at right edge focus = %d, want 1", model.focus)
	}
	model.Update(tea.KeyMsg{Type: tea.KeyDown})
	if model.focus != sectionSources {
		t.Fatalf("down focus = %d, want 3", model.focus)
	}
	model.Update(tea.KeyMsg{Type: tea.KeyDown})
	if model.focus != sectionStatuses {
		t.Fatalf("down focus = %d, want 5", model.focus)
	}
	model.Update(dashboardTestKey("k"))
	if model.focus != sectionSources {
		t.Fatalf("k focus = %d, want 3", model.focus)
	}
	model.Update(tea.KeyMsg{Type: tea.KeyUp})
	if model.focus != sectionRuntime {
		t.Fatalf("up focus = %d, want 1", model.focus)
	}
	model.Update(dashboardTestKey("h"))
	if model.focus != sectionOverview {
		t.Fatalf("h focus = %d, want 0", model.focus)
	}
	model.Update(dashboardTestKey("j"))
	if model.focus != sectionTimeline {
		t.Fatalf("j focus = %d, want 2", model.focus)
	}

	// Summary panels have no row action; Enter must not enter row mode.
	for _, key := range []string{"j", "j"} {
		model.Update(dashboardTestKey(key))
	}
	if model.focus != sectionDomains {
		t.Fatalf("focus = %d, want %d", model.focus, sectionDomains)
	}
	model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if model.rowMode {
		t.Fatal("Enter should not select a non-interactive summary panel")
	}
	if view = model.View(); strings.Contains(view, "Domains · rows") || strings.Contains(view, "> ") {
		t.Fatalf("summary panel entered row mode:\n%s", view)
	}

	// Recent requests is interactive: Enter browses rows, Enter opens details.
	model.Update(dashboardTestKey("l"))
	if model.focus != sectionCommands {
		t.Fatalf("l focus = %d, want %d", model.focus, sectionCommands)
	}
	model.Update(dashboardTestKey("j"))
	if model.focus != sectionRecentRequests {
		t.Fatalf("j focus = %d, want %d", model.focus, sectionRecentRequests)
	}
	if view = model.View(); !strings.Contains(view, "Enter browse request rows") {
		t.Fatalf("interactive request panel missing row hint:\n%s", view)
	}
	model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !model.rowMode {
		t.Fatal("Enter should select an interactive request panel")
	}
	view = model.View()
	for _, text := range []string{"Recent requests · rows", "j/k ↑/↓ requests", "Enter open details", "g/G first/last", "Esc back to sections"} {
		if !strings.Contains(view, text) {
			t.Errorf("row-mode view missing %q:\n%s", text, view)
		}
	}
	// Section movement is disabled until Esc.
	model.Update(dashboardTestKey("l"))
	model.Update(dashboardTestKey("h"))
	if model.focus != sectionRecentRequests {
		t.Fatalf("h/l moved section while rows selected: focus=%d", model.focus)
	}
	model.Update(dashboardTestKey("j"))
	if model.selections[sectionRecentRequests] != 1 {
		t.Fatalf("j selection = %d, want 1", model.selections[sectionRecentRequests])
	}
	model.Update(tea.KeyMsg{Type: tea.KeyDown})
	if model.selections[sectionRecentRequests] != 2 {
		t.Fatalf("down selection = %d, want 2", model.selections[sectionRecentRequests])
	}
	model.Update(tea.KeyMsg{Type: tea.KeyUp})
	model.Update(dashboardTestKey("k"))
	if model.selections[sectionRecentRequests] != 0 {
		t.Fatalf("k selection = %d, want 0", model.selections[sectionRecentRequests])
	}
	model.Update(dashboardTestKey("G"))
	if model.selections[sectionRecentRequests] != 2 {
		t.Fatalf("G selection = %d, want 2", model.selections[sectionRecentRequests])
	}
	model.Update(dashboardTestKey("g"))
	if model.selections[sectionRecentRequests] != 0 {
		t.Fatalf("g selection = %d, want 0", model.selections[sectionRecentRequests])
	}
	// Enter on a request row opens a detail popup; j/k browse requests while open.
	model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !model.detailOpen {
		t.Fatal("Enter on a request row should open the detail popup")
	}
	view = model.View()
	for _, text := range []string{
		"Request details", "2026-12-27 11:59:30 UTC", "Request ID", "three",
		"Method", "GET", "Source", "mirror", "URL", "https://example.net/three/path",
		"Domain", "example.net", "403 · failure", "Cache", "MISS", "500ms", "50 B",
		"Outcome", "blocked", "Severity", "error", "Enter/Esc close request details",
	} {
		if !strings.Contains(view, text) {
			t.Errorf("popup view missing %q:\n%s", text, view)
		}
	}
	model.Update(dashboardTestKey("j"))
	if model.selections[sectionRecentRequests] != 1 || !strings.Contains(model.View(), "two") || !strings.Contains(model.View(), "500 · failure") {
		t.Fatalf("popup did not browse to next request:\n%s", model.View())
	}
	// Esc closes the popup first, then a second Esc deselects the section.
	model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if model.detailOpen || !model.rowMode {
		t.Fatalf("first Esc state detailOpen=%v rowMode=%v", model.detailOpen, model.rowMode)
	}
	model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if model.rowMode {
		t.Fatal("Esc should deselect the section")
	}
	view = model.View()
	if strings.Contains(view, "Recent requests · rows") || strings.Contains(view, "Request details") || !strings.Contains(view, "Enter browse request rows") {
		t.Fatalf("Esc did not restore section mode:\n%s", view)
	}
	// Tab / Shift+Tab remain available for linear section cycling.
	model.Update(tea.KeyMsg{Type: tea.KeyTab})
	if model.focus != sectionOverview {
		t.Fatalf("tab focus = %d, want wrap to 0", model.focus)
	}
	model.Update(tea.KeyMsg{Type: tea.KeyShiftTab})
	if model.focus != sectionRecentRequests {
		t.Fatalf("shift+tab focus = %d", model.focus)
	}

	// Time range keys rebuild the snapshot window.
	model.Update(dashboardTestKey("3"))
	if model.rangeIndex != 2 || model.snapshot.RangeMinutes != 1440 || !strings.Contains(model.View(), "range 24h") {
		t.Fatalf("range 24h = index %d snapshot %d", model.rangeIndex, model.snapshot.RangeMinutes)
	}
	model.Update(dashboardTestKey("5"))
	if model.rangeIndex != 4 || model.snapshot.RangeMinutes != 43200 {
		t.Fatalf("range 30d = index %d snapshot %d", model.rangeIndex, model.snapshot.RangeMinutes)
	}

	// Quit keys return tea.Quit.
	for _, key := range []tea.KeyMsg{dashboardTestKey("q"), {Type: tea.KeyCtrlC}} {
		_, cmd := model.Update(key)
		if cmd == nil {
			t.Fatalf("key %v did not return quit command", key)
		}
		if _, ok := cmd().(tea.QuitMsg); !ok {
			t.Fatalf("key %v did not quit", key)
		}
	}
}

func TestDashboardModelLiveTailPauseAndRuntime(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	model, path := newDashboardTestModel(t, now, dashboardTestEvents(now))
	if model.snapshot.Requests != 3 {
		t.Fatalf("initial snapshot requests = %d", model.snapshot.Requests)
	}

	// A live history append is visible after the next tick without restarting.
	next := cf.DashboardEvent{
		TimestampUnixMS: now.Add(-10 * time.Second).UnixMilli(),
		RequestID:       "four", Method: "GET", Source: "fetch", Domain: "live.example",
		Status: 200, DurationMS: 250, Bytes: 10,
		Success: true, Category: cf.DashboardCategorySuccess,
	}
	appendDashboardEvent(t, path, next)
	model.Update(dashboardTickMsg(now))
	if model.snapshot.Requests != 4 || !strings.Contains(model.View(), "live.example") {
		t.Fatalf("live append not refreshed: requests=%d", model.snapshot.Requests)
	}

	// Pausing freezes updates even if history and runtime change.
	model.Update(dashboardTestKey("p"))
	if !model.paused {
		t.Fatal("p should pause")
	}
	pausedView := model.View()
	if !strings.Contains(pausedView, "PAUSED") {
		t.Fatal("paused state missing from header")
	}
	appendDashboardEvent(t, path, cf.DashboardEvent{
		TimestampUnixMS: now.Add(-5 * time.Second).UnixMilli(),
		RequestID:       "five", Method: "GET", Source: "cookies", Domain: "paused.example",
		Status: 200, DurationMS: 100, Success: true, Category: cf.DashboardCategorySuccess,
	})
	model.Update(dashboardTickMsg(now))
	model.Update(dashboardRuntimeMsg{state: dashboardRuntime{URL: "http://server", Loaded: true, Online: true}})
	if model.snapshot.Requests != 4 || model.runtimeLoaded {
		t.Fatalf("paused model updated: requests=%d runtime=%v", model.snapshot.Requests, model.runtimeLoaded)
	}
	// Unpausing refreshes immediately and resumes live updates.
	model.Update(dashboardTestKey("p"))
	if model.paused || model.snapshot.Requests != 5 {
		t.Fatalf("unpause result paused=%v requests=%d", model.paused, model.snapshot.Requests)
	}

	// Runtime panel shows HTTP health, browser pool and cache info.
	model.Update(dashboardRuntimeMsg{state: dashboardRuntime{
		URL: "http://127.0.0.1:8191", Loaded: true, Online: true,
		BrowsersTotal: 3, BrowsersAvailable: 2, BrowsersBusy: 1, BrowsersRestarting: 0,
		CacheEntries: 4, CacheHostnames: 2,
	}})
	view := model.View()
	for _, text := range []string{"online · http://127.0.0.1:8191", "2/3 available", "busy 1", "4 entries", "2 hostnames"} {
		if !strings.Contains(view, text) {
			t.Errorf("runtime view missing %q:\n%s", text, view)
		}
	}
}

func TestDashboardModelNarrowAndShortTerminal(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	model, _ := newDashboardTestModel(t, now, dashboardTestEvents(now))
	model.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	for i := 0; i < sectionDomains; i++ {
		model.Update(dashboardTestKey("j"))
	}
	view := model.View()
	lines := strings.Split(view, "\n")
	if len(lines) > 24 {
		t.Fatalf("narrow view height = %d > 24", len(lines))
	}
	for i, line := range lines {
		if width := runewidth.StringWidth(line); width > 80 {
			t.Errorf("narrow line %d width = %d > 80: %q", i, width, line)
		}
	}
	if !strings.Contains(view, "Domains") || model.focus != sectionDomains {
		t.Fatalf("focused narrow panel not visible (focus=%d):\n%s", model.focus, view)
	}
	model.Update(dashboardTestKey("l"))
	if model.focus != sectionDomains {
		t.Fatalf("single-column l changed focus to %d", model.focus)
	}
	// Summary panels reject Enter even in narrow mode.
	model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if model.rowMode {
		t.Fatal("narrow summary panel should not enter row mode")
	}
	// Move to Recent requests and open a popup in narrow mode.
	for i := 0; i < sectionRecentRequests-sectionDomains; i++ {
		model.Update(dashboardTestKey("j"))
	}
	if model.focus != sectionRecentRequests {
		t.Fatalf("narrow focus = %d, want %d", model.focus, sectionRecentRequests)
	}
	model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !model.rowMode {
		t.Fatal("narrow Recent requests should enter row mode")
	}
	model.Update(dashboardTestKey("G"))
	model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !model.detailOpen {
		t.Fatal("narrow request row should open popup")
	}
	view = model.View()
	lines = strings.Split(view, "\n")
	if len(lines) > 24 {
		t.Fatalf("narrow popup view height = %d > 24", len(lines))
	}
	for i, line := range lines {
		if width := runewidth.StringWidth(line); width > 80 {
			t.Errorf("narrow popup line %d width = %d > 80: %q", i, width, line)
		}
	}
	if !strings.Contains(view, "Request details") {
		t.Fatalf("narrow popup missing title:\n%s", view)
	}
}

func dashboardLineHasStyle(line dashboardContentLine, style string) bool {
	for _, segment := range line.segments {
		if strings.Contains(segment.style, style) {
			return true
		}
	}
	return false
}

func TestDashboardColorDifferentiatesSectionsAndData(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	model, _ := newDashboardTestModel(t, now, dashboardTestEvents(now))
	model.color = true

	seen := make(map[string]bool)
	view := model.View()
	for section := 0; section < sectionCount; section++ {
		color := dashboardSectionColor(section)
		if color == "" || !strings.HasPrefix(color, "\x1b[") {
			t.Fatalf("section %d missing ANSI accent: %q", section, color)
		}
		if seen[color] {
			t.Fatalf("section %d reuses accent %q", section, color)
		}
		seen[color] = true
		panel := model.renderPanel(section, 60, dashboardPanelHeight)
		if !strings.Contains(panel[0], color) {
			t.Errorf("section %d border missing accent %q: %q", section, color, panel[0])
		}
		if !strings.Contains(view, color) {
			t.Errorf("full view missing section %d accent %q", section, color)
		}
	}

	if !strings.Contains(view, "▸ Overview") {
		t.Errorf("focused panel marker missing from view:\n%s", view)
	}

	model.focus = sectionRuntime
	runtimePanel := model.renderPanel(sectionRuntime, 60, dashboardPanelHeight)
	if !strings.Contains(runtimePanel[0], dashboardSectionColor(sectionRuntime)+ansiBold) {
		t.Errorf("focused runtime panel not bold accent: %q", runtimePanel[0])
	}
	overviewPanel := model.renderPanel(sectionOverview, 60, dashboardPanelHeight)
	if !strings.Contains(overviewPanel[0], dashboardSectionColor(sectionOverview)) {
		t.Errorf("unfocused overview panel lost accent: %q", overviewPanel[0])
	}
	if strings.Contains(overviewPanel[0], "▸ ") {
		t.Errorf("unfocused overview panel has focus marker: %q", overviewPanel[0])
	}

	// Overview failure/success bars and rates are semantically colored.
	overview := model.panelContent(sectionOverview, 58, 5)
	if !dashboardLineHasStyle(overview[1], ansiGreen) || !dashboardLineHasStyle(overview[2], ansiBrightRed) {
		t.Errorf("overview success/failure rows missing semantic colors: %+v", overview)
	}
	// Failure causes use the red failure accent and colored counts/bars.
	failures := model.panelContent(sectionFailures, 58, 5)
	foundFailureColor := false
	for _, line := range failures[1:] {
		if dashboardLineHasStyle(line, ansiBrightRed) {
			foundFailureColor = true
		}
	}
	if !foundFailureColor {
		t.Errorf("failure causes rows have no red styling: %+v", failures)
	}
	// Status codes are colored by code: 200 green, 500/403 red.
	statuses := model.panelContent(sectionStatuses, 58, 5)
	statusColors := map[string]bool{}
	for _, line := range statuses[1:] {
		fields := strings.Fields(line.text)
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "200":
			statusColors["200-green"] = dashboardLineHasStyle(line, ansiGreen)
		case "500", "403":
			statusColors[fields[0]+"-red"] = dashboardLineHasStyle(line, ansiBrightRed)
		}
	}
	for _, key := range []string{"200-green", "500-red", "403-red"} {
		if !statusColors[key] {
			t.Errorf("status %s missing expected color: %+v", key, statuses)
		}
	}
	// Timeline chart distinguishes success bars from failure bars.
	timeline := model.panelContent(sectionTimeline, 58, 5)
	timelineSuccess, timelineFailure := false, false
	for _, line := range timeline {
		if dashboardLineHasStyle(line, ansiGreen+ansiBold) {
			timelineSuccess = true
		}
		if dashboardLineHasStyle(line, ansiBrightRed+ansiBold) {
			timelineFailure = true
		}
	}
	if !timelineSuccess || !timelineFailure {
		t.Errorf("timeline lacks success/failure bar colors: success=%v failure=%v", timelineSuccess, timelineFailure)
	}

	// Selected rows keep reverse video while retaining semantic foreground color.
	model.focus = sectionRecentRequests
	model.selections[sectionRecentRequests] = 0
	model.rowMode = true
	selectedLine := model.panelContent(sectionRecentRequests, 58, 5)[1]
	rendered := dashboardRenderContentLine(selectedLine, 58, true)
	if !selectedLine.selected || !strings.Contains(rendered, ansiReverse) || !strings.Contains(rendered, dashboardSectionColor(sectionRecentRequests)) {
		t.Errorf("selected row lost reverse/segment styling: %q", rendered)
	}
	line := dashboardContentLine{
		text:     "hello",
		selected: true,
		segments: []dashboardTextSegment{{start: 0, width: 5, style: ansiRed}},
	}
	if got := dashboardRenderContentLine(line, 8, true); !strings.Contains(got, ansiRed+ansiReverse+"hello") {
		t.Errorf("combined segment+selection styles = %q", got)
	}
	if got := dashboardRenderContentLine(line, 8, false); got != "hello   " {
		t.Errorf("color-disabled render = %q, want plain padded text", got)
	}
	highlight := dashboardContentLine{
		text:           "█ x",
		segments:       []dashboardTextSegment{{start: 0, width: 1, style: ansiGreen}},
		highlightStart: 0,
		highlightWidth: 1,
	}
	if got := dashboardRenderContentLine(highlight, 6, true); !strings.Contains(got, ansiGreen+ansiReverse+"█") {
		t.Errorf("timeline column highlight = %q", got)
	}
}

func TestDashboardInteractiveSectionsPopupAndMouseClick(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	model, _ := newDashboardTestModel(t, now, dashboardTestEvents(now))

	// Summary panels do not allow Enter/row mode.
	for _, section := range []int{
		sectionOverview, sectionSources, sectionFailures,
		sectionStatuses, sectionDomains, sectionCommands,
	} {
		model.focus = section
		model.rowMode = false
		model.detailOpen = false
		model.runtimeOpen = false
		model.Update(tea.KeyMsg{Type: tea.KeyEnter})
		if model.rowMode || model.detailOpen || model.runtimeOpen {
			t.Fatalf("section %q should not enter row mode or open a popup", dashboardSectionTitles[section])
		}
		if strings.Contains(model.View(), dashboardSectionTitles[section]+" · rows") {
			t.Fatalf("section %q rendered row-mode title", dashboardSectionTitles[section])
		}
	}
	// Runtime opens its own details popup directly, without row mode.
	model.focus = sectionRuntime
	model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !model.runtimeOpen || model.rowMode || model.detailOpen {
		t.Fatalf("Runtime Enter state runtimeOpen=%v rowMode=%v detailOpen=%v", model.runtimeOpen, model.rowMode, model.detailOpen)
	}
	if view := model.View(); !strings.Contains(view, "Runtime details") || !strings.Contains(view, "Enter/Esc close runtime details") {
		t.Fatalf("runtime details popup missing:\n%s", view)
	}
	model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if model.runtimeOpen {
		t.Fatal("Esc should close runtime details popup")
	}

	// Timeline rows are interactive (bucket highlight/detail), but do not open a request popup.
	model.focus = sectionTimeline
	model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !model.rowMode {
		t.Fatal("timeline should enter row mode")
	}
	view := model.View()
	if !strings.Contains(view, "Activity timeline · rows") || !strings.Contains(view, "j/k ↑/↓ buckets") {
		t.Fatalf("timeline row mode missing hints:\n%s", view)
	}
	model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if model.detailOpen {
		t.Fatal("timeline Enter should not open request details")
	}
	model.Update(tea.KeyMsg{Type: tea.KeyEsc})

	// Recent failures rows also open the request detail popup.
	model.focus = sectionRecentFailures
	model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !model.rowMode {
		t.Fatal("recent failures should enter row mode")
	}
	model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !model.detailOpen {
		t.Fatal("recent failures row should open details")
	}
	view = model.View()
	for _, text := range []string{"Request details", "three", "example.net", "403 · failure"} {
		if !strings.Contains(view, text) {
			t.Errorf("recent failure popup missing %q:\n%s", text, view)
		}
	}

	// A request panel with no rows cannot enter row mode.
	empty, _ := newDashboardTestModel(t, now, nil)
	empty.focus = sectionRecentRequests
	empty.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if empty.rowMode || empty.detailOpen {
		t.Fatal("empty recent requests should not enter row mode")
	}

	// Mouse click on a request row selects it and opens the popup.
	fresh, _ := newDashboardTestModel(t, now, dashboardTestEvents(now))
	// 120x40 two-column layout: sectionRecentRequests is right column, row 4;
	// panel content row 1 (first request) is body line 30, screen line 32.
	fresh.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: 70, Y: 32})
	if fresh.focus != sectionRecentRequests || !fresh.rowMode || !fresh.detailOpen || fresh.selections[sectionRecentRequests] != 0 {
		t.Fatalf("mouse request click state focus=%d rowMode=%v detailOpen=%v selection=%d",
			fresh.focus, fresh.rowMode, fresh.detailOpen, fresh.selections[sectionRecentRequests])
	}
	view = fresh.View()
	for _, text := range []string{"Request details", "three", "example.net", "403 · failure"} {
		if !strings.Contains(view, text) {
			t.Errorf("mouse-opened popup missing %q:\n%s", text, view)
		}
	}
	// Mouse release must not dismiss the popup; a fresh click does.
	fresh.Update(tea.MouseMsg{Action: tea.MouseActionRelease, Button: tea.MouseButtonNone, X: 70, Y: 32})
	if !fresh.detailOpen {
		t.Fatal("mouse release should not close the popup")
	}
	fresh.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: 1, Y: 1})
	if fresh.detailOpen {
		t.Fatal("click while popup open should close it")
	}

	// Clicking a summary panel focuses it without entering row mode.
	// Domains is left column, row 3; first row is body line 23, screen line 25.
	fresh.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: 10, Y: 25})
	if fresh.focus != sectionDomains || fresh.rowMode || fresh.detailOpen {
		t.Fatalf("mouse summary click state focus=%d rowMode=%v detailOpen=%v",
			fresh.focus, fresh.rowMode, fresh.detailOpen)
	}
}

func TestDashboardColorEnabledEnv(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "1")
	if dashboardColorEnabled() {
		t.Fatal("NO_COLOR should disable dashboard colors")
	}
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "dumb")
	if dashboardColorEnabled() {
		t.Fatal("TERM=dumb should disable dashboard colors")
	}
	t.Setenv("TERM", "xterm-256color")
	if !dashboardColorEnabled() {
		t.Fatal("normal terminal should enable dashboard colors")
	}
}

func TestFetchDashboardRuntime(t *testing.T) {
	var authSeen string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-auth-token") != "secret" {
			authSeen = r.Header.Get("x-auth-token")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
			io.WriteString(w, `{"status":"ok","started_at_ms":1700000000000,"uptime_seconds":42}`)
		case "/browsers":
			io.WriteString(w, `{"total":2,"available":1,"busy":1,"restarting":0,"browsers":[{"index":0,"state":"busy","jobs":1,"pid":123},{"index":1,"state":"available","jobs":0}]}`)
		case "/cache/stats":
			io.WriteString(w, `{"cached_entries":7,"total_hostnames":3,"hostnames":["a.example","b.example","c.example"]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	state := fetchDashboardRuntime(context.Background(), cf.NewClient(srv.URL, "secret"), srv.URL)
	if authSeen != "" || !state.Loaded || !state.Online || state.Error != "" {
		t.Fatalf("runtime state = %+v authSeen=%q", state, authSeen)
	}
	if state.BrowsersTotal != 2 || state.BrowsersAvailable != 1 || state.BrowsersBusy != 1 ||
		state.CacheEntries != 7 || state.CacheHostnames != 3 ||
		state.StartedAtUnixMS != 1700000000000 || state.UptimeSeconds != 42 {
		t.Fatalf("runtime metrics = %+v", state)
	}
	if len(state.Browsers) != 2 || state.Browsers[0].State != "busy" || state.Browsers[0].PID == nil || *state.Browsers[0].PID != 123 {
		t.Fatalf("runtime browsers = %+v", state.Browsers)
	}
	if !reflect.DeepEqual(state.CacheDomains, []string{"a.example", "b.example", "c.example"}) {
		t.Fatalf("runtime cache domains = %v", state.CacheDomains)
	}
	offline := fetchDashboardRuntime(context.Background(), cf.NewClient("http://127.0.0.1:1", ""), "http://127.0.0.1:1")
	if !offline.Loaded || offline.Online {
		t.Fatalf("offline runtime = %+v", offline)
	}
}

func TestDashboardRuntimePopupUptimeDomainsAndScroll(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	model, _ := newDashboardTestModel(t, now, dashboardTestEvents(now))
	pid := 123
	domains := make([]string, 0, 14)
	for i := 1; i <= 14; i++ {
		domains = append(domains, fmt.Sprintf("domain-%02d.example", i))
	}
	model.Update(dashboardRuntimeMsg{state: dashboardRuntime{
		URL: "http://127.0.0.1:8191", Loaded: true, Online: true,
		StartedAtUnixMS: now.Add(-90 * time.Second).UnixMilli(), UptimeSeconds: 90,
		BrowsersTotal: 2, BrowsersAvailable: 1, BrowsersBusy: 1, BrowsersRestarting: 0,
		Browsers: []cf.BrowserStats{
			{Index: 0, State: "busy", Jobs: 1, PID: &pid},
			{Index: 1, State: "available", Jobs: 0},
		},
		CacheEntries: 7, CacheHostnames: len(domains), CacheDomains: domains,
	}})
	view := model.View()
	for _, text := range []string{"uptime 1m 30s", "online · http://127.0.0.1:8191", "7 entries", "14 hostnames"} {
		if !strings.Contains(view, text) {
			t.Errorf("runtime/header view missing %q:\n%s", text, view)
		}
	}
	if !strings.Contains(view, "∞") && !strings.Contains(view, "14 hostnames") {
		t.Fatalf("hostname count missing:\n%s", view)
	}

	// Keyboard navigation: Overview -> Runtime, Enter opens runtime details.
	model.Update(dashboardTestKey("l"))
	if model.focus != sectionRuntime {
		t.Fatalf("focus = %d, want runtime", model.focus)
	}
	if view = model.View(); !strings.Contains(view, "Enter runtime details") {
		t.Fatalf("runtime focus hint missing:\n%s", view)
	}
	model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !model.runtimeOpen || model.rowMode || model.detailOpen {
		t.Fatalf("runtime popup state runtimeOpen=%v rowMode=%v detailOpen=%v", model.runtimeOpen, model.rowMode, model.detailOpen)
	}
	view = model.View()
	for _, text := range []string{
		"Runtime details", "Server", "http://127.0.0.1:8191", "Status", "online",
		"Uptime", "1m 30s", "Started", "2026-12-27 11:58:30 UTC",
		"Browser pool", "1 available / 2 total", "busy 1", "restarting 0",
		"Browser 0", "busy · jobs 1 · pid 123", "Browser 1", "available · jobs 0 · pid —",
		"Cache", "7 entries", "Hostnames", "14", "Domains",
		"domain-01.example", "domain-14.example", "History", "Events", "3 retained",
		"History err", "Playback", "LIVE · range 1h · refresh 1s",
		"Enter/Esc close runtime details", "j/k ↑/↓ scroll",
	} {
		if !strings.Contains(view, text) {
			t.Errorf("runtime popup missing %q:\n%s", text, view)
		}
	}
	model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if model.runtimeOpen {
		t.Fatal("Enter should close runtime popup")
	}

	// Narrow terminal scrolls through every detail line, including all cached domains.
	model.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	model.focus = sectionRuntime
	model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !model.runtimeOpen {
		t.Fatal("runtime popup did not open in narrow mode")
	}
	view = model.View()
	lines := strings.Split(view, "\n")
	if len(lines) > 24 {
		t.Fatalf("narrow runtime popup height = %d > 24", len(lines))
	}
	for i, line := range lines {
		if width := runewidth.StringWidth(line); width > 80 {
			t.Errorf("narrow runtime popup line %d width = %d > 80: %q", i, width, line)
		}
	}
	if !strings.Contains(view, "Runtime details") {
		t.Fatalf("narrow runtime popup missing title:\n%s", view)
	}
	maxScroll := model.maxRuntimeScroll()
	if maxScroll <= 0 {
		t.Fatalf("expected scrollable narrow runtime popup, maxScroll=%d", maxScroll)
	}
	model.Update(dashboardTestKey("j"))
	if model.runtimeScroll != 1 {
		t.Fatalf("j runtime scroll = %d, want 1", model.runtimeScroll)
	}
	model.Update(dashboardTestKey("G"))
	if model.runtimeScroll != maxScroll {
		t.Fatalf("G runtime scroll = %d, want %d", model.runtimeScroll, maxScroll)
	}
	model.Update(dashboardTestKey("g"))
	if model.runtimeScroll != 0 {
		t.Fatalf("g runtime scroll = %d, want 0", model.runtimeScroll)
	}
	var all strings.Builder
	for _, line := range model.runtimeDetailContent(dashboardPopupWidth(80, 72)) {
		all.WriteString(line.text)
		all.WriteByte('\n')
	}
	for _, domain := range domains {
		if !strings.Contains(all.String(), domain) {
			t.Errorf("runtime popup content missing cached domain %q", domain)
		}
	}
	model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if model.runtimeOpen {
		t.Fatal("Esc should close narrow runtime popup")
	}

	// Mouse click on the Runtime panel opens the popup; another click closes it.
	model.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	model.focus = sectionOverview
	model.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: 70, Y: 4})
	if model.focus != sectionRuntime || !model.runtimeOpen {
		t.Fatalf("runtime click state focus=%d runtimeOpen=%v", model.focus, model.runtimeOpen)
	}
	model.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: 1, Y: 1})
	if model.runtimeOpen {
		t.Fatal("click while runtime popup open should close it")
	}
}

func TestDashboardTimelineTracksLatestBucketUntilBrowsing(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 7, 0, time.UTC)
	model, _ := newDashboardTestModel(t, now, dashboardTestEvents(now))
	latest := len(model.snapshot.Timeline) - 1
	if latest != 11 {
		t.Fatalf("1h timeline buckets = %d, want 12", len(model.snapshot.Timeline))
	}
	if model.selections[sectionTimeline] != latest {
		t.Fatalf("section-mode timeline selection = %d, want latest %d", model.selections[sectionTimeline], latest)
	}
	model.focus = sectionTimeline
	model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !model.rowMode {
		t.Fatal("timeline should enter row mode")
	}
	model.Update(dashboardTestKey("k"))
	if model.selections[sectionTimeline] != latest-1 {
		t.Fatalf("timeline k selection = %d, want %d", model.selections[sectionTimeline], latest-1)
	}
	model.Update(dashboardTickMsg(now))
	if model.selections[sectionTimeline] != latest-1 {
		t.Fatalf("timeline row-mode selection was reset to %d", model.selections[sectionTimeline])
	}
	model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model.Update(dashboardTickMsg(now))
	if model.selections[sectionTimeline] != latest {
		t.Fatalf("section-mode timeline did not return to latest: %d", model.selections[sectionTimeline])
	}
	// Advancing the clock by a full 5m bucket keeps the selection on the new latest bucket.
	next := now.Add(5 * time.Minute)
	model.nowFn = func() time.Time { return next }
	model.Update(dashboardTickMsg(next))
	if model.selections[sectionTimeline] != len(model.snapshot.Timeline)-1 {
		t.Fatalf("timeline selection did not follow latest after bucket advance: %d", model.selections[sectionTimeline])
	}
	if got := model.snapshot.Timeline[model.selections[sectionTimeline]]; got.EndUnixMS != next.Truncate(5*time.Minute).Add(5*time.Minute).UnixMilli() {
		t.Fatalf("latest timeline bucket end = %d, want %d", got.EndUnixMS, next.Truncate(5*time.Minute).Add(5*time.Minute).UnixMilli())
	}
}

func TestDashboardTableWidthsCacheColumnsAndColors(t *testing.T) {
	headers := []string{"Time", "Method", "Source/Command", "Status", "Cache", "Domain", "Dur"}
	weights := []int{1, 1, 3, 1, 1, 2, 1}
	widths := dashboardTableWidths(headers, weights, 56)
	sum := 0
	for i, width := range widths {
		if width < 1 {
			t.Fatalf("width %d = %d", i, width)
		}
		sum += width
	}
	if sum+len(headers)-1 != 56 {
		t.Fatalf("table widths = %v sum=%d, want content width 56", widths, sum+len(headers)-1)
	}
	if again := dashboardTableWidths(headers, weights, 56); !reflect.DeepEqual(widths, again) {
		t.Fatalf("table widths not deterministic: %v vs %v", widths, again)
	}
	// Narrow widths shrink deterministically while preserving columns.
	narrow := dashboardTableWidths(headers, weights, 24)
	narrowSum := 0
	for _, width := range narrow {
		if width < 1 {
			t.Fatalf("narrow width = %v", narrow)
		}
		narrowSum += width
	}
	if narrowSum+len(headers)-1 != 24 {
		t.Fatalf("narrow widths = %v sum=%d", narrow, narrowSum+len(headers)-1)
	}
	// Bars snap to a stable nice axis instead of changing on every count.
	if got := dashboardNiceAxisMax(3); got != 5 {
		t.Fatalf("nice axis(3) = %d, want 5", got)
	}
	if got := dashboardNiceAxisMax(7); got != 10 {
		t.Fatalf("nice axis(7) = %d, want 10", got)
	}
	rowsA := dashboardStatRows([]cf.DashboardStat{{Name: "html", Requests: 3, Failures: 1}}, 8)
	rowsB := dashboardStatRows([]cf.DashboardStat{{Name: "html", Requests: 4, Failures: 1}}, 8)
	if rowsA[0][4] == rowsB[0][4] && len(rowsA[0][4]) != len("████░░░░") {
		t.Fatalf("bar width changed: %q vs %q", rowsA[0][4], rowsB[0][4])
	}

	cacheCases := []struct {
		event  cf.DashboardEvent
		text   string
		detail string
		style  string
	}{
		{cf.DashboardEvent{CacheStatus: cf.DashboardCacheHit, CacheSource: "response"}, "HIT", "HIT · response", ansiGreen + ansiBold},
		{cf.DashboardEvent{CacheStatus: cf.DashboardCacheMiss}, "MISS", "MISS", ansiYellow},
		{cf.DashboardEvent{CacheStatus: cf.DashboardCacheDisabled}, "OFF", "OFF", ansiGray},
		{cf.DashboardEvent{}, "—", "—", ansiGray},
	}
	for _, tc := range cacheCases {
		if got := dashboardCacheText(tc.event); got != tc.text {
			t.Errorf("cache text(%+v) = %q, want %q", tc.event, got, tc.text)
		}
		if got := dashboardCacheDetail(tc.event); got != tc.detail {
			t.Errorf("cache detail(%+v) = %q, want %q", tc.event, got, tc.detail)
		}
		if got := dashboardCacheStyle(tc.event); got != tc.style {
			t.Errorf("cache style(%+v) = %q, want %q", tc.event, got, tc.style)
		}
	}

	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	model, _ := newDashboardTestModel(t, now, dashboardTestEvents(now))
	model.color = true
	lines := model.panelContent(sectionRecentRequests, 58, 5)
	if !strings.Contains(lines[0].text, "Cache") {
		t.Fatalf("recent requests header missing Cache: %q", lines[0].text)
	}
	if !strings.Contains(lines[1].text, "MISS") {
		t.Fatalf("recent requests row missing MISS: %q", lines[1].text)
	}
	if !dashboardLineHasStyle(lines[1], ansiYellow) || !dashboardLineHasStyle(lines[3], ansiGreen+ansiBold) {
		t.Fatalf("cache cell colors missing: line1=%+v line3=%+v", lines[1].segments, lines[3].segments)
	}
	failureLines := model.panelContent(sectionRecentFailures, 58, 5)
	if !strings.Contains(failureLines[0].text, "Cache") || !strings.Contains(failureLines[1].text, "MISS") {
		t.Fatalf("recent failures missing cache column: %q / %q", failureLines[0].text, failureLines[1].text)
	}
	// Timeline uses fixed aligned buckets and a stable axis label.
	timeline := model.panelContent(sectionTimeline, 58, 5)
	if !strings.Contains(timeline[0].text, "max ") || !strings.Contains(timeline[0].text, "axis ") {
		t.Fatalf("timeline scale missing axis: %q", timeline[0].text)
	}
}
