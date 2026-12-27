package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-runewidth"

	cf "github.com/athuld/GoAndBypassCloudflare"
)

const (
	dashboardPanelHeight = 7
	dashboardDefaultURL  = "http://127.0.0.1:8191"
)

type dashboardRangeOption struct {
	Key     string
	Label   string
	Minutes int
}

var dashboardRangeOptions = []dashboardRangeOption{
	{Key: "1", Label: "15m", Minutes: 15},
	{Key: "2", Label: "1h", Minutes: 60},
	{Key: "3", Label: "24h", Minutes: 1440},
	{Key: "4", Label: "7d", Minutes: 10080},
	{Key: "5", Label: "30d", Minutes: 43200},
}

type dashboardCLIConfig struct {
	HistoryFile string
	ServerURL   string
	AuthToken   string
	RangeIndex  int
	Refresh     time.Duration
}

func defaultDashboardCLIConfig() dashboardCLIConfig {
	historyFile := strings.TrimSpace(os.Getenv("CF_DASHBOARD_HISTORY_FILE"))
	if historyFile == "" {
		historyFile = "dashboard-history.jsonl"
	}
	serverURL := strings.TrimSpace(os.Getenv("CF_DASHBOARD_URL"))
	if serverURL == "" {
		serverURL = dashboardDefaultURL
	}
	rangeIndex := 1
	if label := strings.TrimSpace(os.Getenv("CF_DASHBOARD_RANGE")); label != "" {
		if idx, ok := dashboardRangeIndex(label); ok {
			rangeIndex = idx
		}
	}
	return dashboardCLIConfig{
		HistoryFile: historyFile,
		ServerURL:   serverURL,
		AuthToken:   os.Getenv("CF_AUTH_TOKEN"),
		RangeIndex:  rangeIndex,
		Refresh:     750 * time.Millisecond,
	}
}

func dashboardRangeIndex(label string) (int, bool) {
	label = strings.ToLower(strings.TrimSpace(label))
	for i, option := range dashboardRangeOptions {
		if option.Label == label || option.Key == label {
			return i, true
		}
	}
	return 0, false
}

func parseDashboardArgs(args []string, stderr io.Writer) (dashboardCLIConfig, error) {
	cfg := defaultDashboardCLIConfig()
	rangeLabel := dashboardRangeOptions[cfg.RangeIndex].Label
	fs := flag.NewFlagSet("goandbypasscloudflare dashboard", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&cfg.HistoryFile, "history-file", cfg.HistoryFile, "dashboard JSONL history file")
	fs.StringVar(&cfg.ServerURL, "url", cfg.ServerURL, "running server URL for runtime stats (empty disables)")
	fs.StringVar(&cfg.AuthToken, "auth-token", cfg.AuthToken, "x-auth-token for runtime stats")
	fs.StringVar(&rangeLabel, "range", rangeLabel, "time range: 15m, 1h, 24h, 7d or 30d")
	fs.DurationVar(&cfg.Refresh, "refresh", cfg.Refresh, "live refresh interval")
	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	if fs.NArg() > 0 {
		return cfg, fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	index, ok := dashboardRangeIndex(rangeLabel)
	if !ok {
		return cfg, fmt.Errorf("invalid range %q: use 15m, 1h, 24h, 7d or 30d", rangeLabel)
	}
	cfg.RangeIndex = index
	if cfg.Refresh < 50*time.Millisecond {
		return cfg, errors.New("refresh interval must be at least 50ms")
	}
	cfg.HistoryFile = strings.TrimSpace(cfg.HistoryFile)
	if cfg.HistoryFile == "" {
		cfg.HistoryFile = "dashboard-history.jsonl"
	}
	return cfg, nil
}

func runDashboard(args []string) int {
	cfg, err := parseDashboardArgs(args, os.Stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	model := newDashboardModel(cfg)
	program := tea.NewProgram(model, tea.WithAltScreen(), tea.WithMouseCellMotion())
	if _, err := program.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "dashboard:", err)
		return 1
	}
	return 0
}

type dashboardRuntime struct {
	URL                string
	Loaded             bool
	Online             bool
	Error              string
	BrowsersTotal      int
	BrowsersAvailable  int
	BrowsersBusy       int
	BrowsersRestarting int
	CacheEntries       int
	CacheHostnames     int
}

type dashboardRuntimeMsg struct {
	state dashboardRuntime
}

type dashboardTickMsg time.Time

func fetchDashboardRuntime(ctx context.Context, client *cf.Client, serverURL string) dashboardRuntime {
	state := dashboardRuntime{URL: serverURL, Loaded: true}
	health, err := client.Health(ctx)
	if err != nil || health == nil || health.Status != "ok" {
		state.Error = "unreachable"
		return state
	}
	state.Online = true
	if pool, err := client.Browsers(ctx); err == nil && pool != nil {
		state.BrowsersTotal = pool.Total
		state.BrowsersAvailable = pool.Available
		state.BrowsersBusy = pool.Busy
		state.BrowsersRestarting = pool.Restarting
	}
	if cache, err := client.CacheStats(ctx); err == nil && cache != nil {
		state.CacheEntries = cache.CachedEntries
		state.CacheHostnames = cache.TotalHostnames
	}
	return state
}

const (
	sectionOverview = iota
	sectionRuntime
	sectionTimeline
	sectionSources
	sectionFailures
	sectionStatuses
	sectionDomains
	sectionCommands
	sectionRecentFailures
	sectionRecentRequests
	sectionCount
)

var dashboardSectionTitles = []string{
	"Overview",
	"Runtime",
	"Activity timeline",
	"Sources",
	"Failure causes",
	"Status codes",
	"Domains",
	"Commands",
	"Recent failures",
	"Recent requests",
}

const (
	ansiReset         = "\x1b[0m"
	ansiBold          = "\x1b[1m"
	ansiDim           = "\x1b[2m"
	ansiReverse       = "\x1b[7m"
	ansiRed           = "\x1b[31m"
	ansiGreen         = "\x1b[32m"
	ansiYellow        = "\x1b[33m"
	ansiBlue          = "\x1b[34m"
	ansiMagenta       = "\x1b[35m"
	ansiCyan          = "\x1b[36m"
	ansiGray          = "\x1b[90m"
	ansiBrightRed     = "\x1b[91m"
	ansiBrightGreen   = "\x1b[92m"
	ansiBrightYellow  = "\x1b[93m"
	ansiBrightBlue    = "\x1b[94m"
	ansiBrightMagenta = "\x1b[95m"
	ansiBrightCyan    = "\x1b[96m"
	ansiOrange        = "\x1b[38;5;208m"
	ansiSoftGreen     = "\x1b[38;5;114m"
)

// dashboardSectionColors gives every dashboard panel its own accent color so
// sections stay visually distinct even when they are not focused.
var dashboardSectionColors = []string{
	ansiBrightCyan,    // Overview
	ansiBrightBlue,    // Runtime
	ansiBrightMagenta, // Activity timeline
	ansiCyan,          // Sources
	ansiBrightRed,     // Failure causes
	ansiBrightYellow,  // Status codes
	ansiBrightGreen,   // Domains
	ansiOrange,        // Commands
	ansiRed,           // Recent failures
	ansiSoftGreen,     // Recent requests
}

func dashboardSectionColor(section int) string {
	if section >= 0 && section < len(dashboardSectionColors) {
		return dashboardSectionColors[section]
	}
	return ansiGray
}

// dashboardSectionInteractive reports whether a panel's rows have an action
// (timeline bucket details or opening request details). Summary panels stay
// section-only so Enter does not enter an unusable row mode.
func dashboardSectionInteractive(section int) bool {
	switch section {
	case sectionTimeline, sectionRecentFailures, sectionRecentRequests:
		return true
	}
	return false
}

func dashboardColorEnabled() bool {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	return true
}

type dashboardTextSegment struct {
	start int
	width int
	style string
}

type dashboardContentLine struct {
	text           string
	selected       bool
	style          string
	segments       []dashboardTextSegment
	highlightStart int
	highlightWidth int
}

type dashboardModel struct {
	opts            dashboardCLIConfig
	tailer          *cf.DashboardTailer
	events          []cf.DashboardEvent
	snapshot        cf.DashboardSnapshot
	rangeIndex      int
	paused          bool
	focus           int
	rowMode         bool
	detailOpen      bool
	selections      [sectionCount]int
	width           int
	height          int
	color           bool
	updatedAt       time.Time
	historyErr      string
	nowFn           func() time.Time
	runtimeFn       func(context.Context) dashboardRuntime
	runtime         dashboardRuntime
	runtimeLoaded   bool
	tickCount       int
	refreshInterval time.Duration
}

func newDashboardModel(opts dashboardCLIConfig) *dashboardModel {
	if opts.RangeIndex < 0 || opts.RangeIndex >= len(dashboardRangeOptions) {
		opts.RangeIndex = 1
	}
	if opts.Refresh <= 0 {
		opts.Refresh = 750 * time.Millisecond
	}
	m := &dashboardModel{
		opts:            opts,
		tailer:          cf.NewDashboardTailer(opts.HistoryFile),
		rangeIndex:      opts.RangeIndex,
		width:           120,
		height:          40,
		color:           dashboardColorEnabled(),
		nowFn:           time.Now,
		refreshInterval: opts.Refresh,
		runtime:         dashboardRuntime{URL: opts.ServerURL},
	}
	if strings.TrimSpace(opts.ServerURL) != "" {
		client := cf.NewClient(opts.ServerURL, opts.AuthToken)
		serverURL := opts.ServerURL
		m.runtimeFn = func(ctx context.Context) dashboardRuntime {
			return fetchDashboardRuntime(ctx, client, serverURL)
		}
	}
	m.pollAndRefresh()
	return m
}

func (m *dashboardModel) currentRange() dashboardRangeOption {
	return dashboardRangeOptions[m.rangeIndex]
}

func (m *dashboardModel) pollAndRefresh() {
	if m.tailer != nil {
		if _, err := m.tailer.Poll(); err != nil {
			m.historyErr = "history read error"
		} else {
			m.historyErr = ""
		}
		m.events = m.tailer.Events()
	}
	m.refreshSnapshot()
}

func (m *dashboardModel) refreshSnapshot() {
	now := time.Now()
	if m.nowFn != nil {
		now = m.nowFn()
	}
	m.snapshot = cf.BuildDashboardSnapshot(m.events, m.currentRange().Minutes, now)
	m.updatedAt = now
	for section := 0; section < sectionCount; section++ {
		m.clampSelection(section)
	}
	if m.rowMode && !dashboardSectionInteractive(m.focus) {
		m.rowMode = false
	}
	if m.detailOpen {
		if _, ok := m.selectedRequestEvent(); !ok {
			m.detailOpen = false
		}
	}
}

func (m *dashboardModel) sectionRowCount(section int) int {
	switch section {
	case sectionOverview, sectionRuntime:
		return 5
	case sectionTimeline:
		return len(m.snapshot.Timeline)
	case sectionSources:
		return len(m.snapshot.Sources)
	case sectionFailures:
		return len(m.snapshot.Categories)
	case sectionStatuses:
		return len(m.snapshot.Statuses)
	case sectionDomains:
		return len(m.snapshot.Domains)
	case sectionCommands:
		return len(m.snapshot.Commands)
	case sectionRecentFailures:
		return len(m.snapshot.RecentFailures)
	case sectionRecentRequests:
		return len(m.snapshot.Recent)
	}
	return 0
}

func (m *dashboardModel) clampSelection(section int) {
	count := m.sectionRowCount(section)
	if count <= 0 {
		m.selections[section] = 0
		return
	}
	if m.selections[section] < 0 {
		m.selections[section] = 0
	}
	if m.selections[section] >= count {
		m.selections[section] = count - 1
	}
}

func (m *dashboardModel) selectedRequestEvent() (cf.DashboardEvent, bool) {
	var events []cf.DashboardEvent
	switch m.focus {
	case sectionRecentFailures:
		events = m.snapshot.RecentFailures
	case sectionRecentRequests:
		events = m.snapshot.Recent
	default:
		return cf.DashboardEvent{}, false
	}
	if len(events) == 0 {
		return cf.DashboardEvent{}, false
	}
	index := clampDashboardIndex(m.selections[m.focus], len(events))
	return events[index], true
}

func (m *dashboardModel) moveSelection(delta int) {
	section := m.focus
	count := m.sectionRowCount(section)
	if count <= 0 {
		m.selections[section] = 0
		return
	}
	next := m.selections[section] + delta
	if next < 0 {
		next = 0
	}
	if next >= count {
		next = count - 1
	}
	m.selections[section] = next
}

func (m *dashboardModel) moveFocus(deltaCol, deltaRow int) {
	cols := 1
	if m.width >= 100 {
		cols = 2
	}
	if cols == 1 {
		if deltaRow == 0 {
			return
		}
		next := m.focus + deltaRow
		if next < 0 {
			next = 0
		}
		if next >= sectionCount {
			next = sectionCount - 1
		}
		m.focus = next
		m.clampSelection(m.focus)
		return
	}
	rows := sectionCount / cols
	row := m.focus / cols
	col := m.focus % cols
	row += deltaRow
	col += deltaCol
	if row < 0 {
		row = 0
	}
	if row >= rows {
		row = rows - 1
	}
	if col < 0 {
		col = 0
	}
	if col >= cols {
		col = cols - 1
	}
	m.focus = row*cols + col
	m.clampSelection(m.focus)
}

func (m *dashboardModel) moveFocusLinear(delta int) {
	next := (m.focus + delta) % sectionCount
	if next < 0 {
		next += sectionCount
	}
	m.focus = next
	m.clampSelection(m.focus)
}

func (m *dashboardModel) Init() tea.Cmd {
	return tea.Batch(m.tickCmd(), m.runtimeCmd())
}

func (m *dashboardModel) tickCmd() tea.Cmd {
	interval := m.refreshInterval
	if interval <= 0 {
		interval = 750 * time.Millisecond
	}
	return tea.Tick(interval, func(t time.Time) tea.Msg { return dashboardTickMsg(t) })
}

func (m *dashboardModel) runtimeCmd() tea.Cmd {
	if m.runtimeFn == nil {
		return nil
	}
	fetch := m.runtimeFn
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		return dashboardRuntimeMsg{state: fetch(ctx)}
	}
}

func (m *dashboardModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		if msg.Width > 0 {
			m.width = msg.Width
		}
		if msg.Height > 0 {
			m.height = msg.Height
		}
	case dashboardTickMsg:
		if !m.paused {
			m.tickCount++
			m.pollAndRefresh()
			if m.tickCount%4 == 0 && m.runtimeFn != nil {
				return m, tea.Batch(m.tickCmd(), m.runtimeCmd())
			}
		}
		return m, m.tickCmd()
	case dashboardRuntimeMsg:
		if !m.paused {
			m.runtime = msg.state
			m.runtimeLoaded = true
		}
	case tea.MouseMsg:
		m.handleMouseClick(msg)
	case tea.KeyMsg:
		key := msg.String()
		if m.detailOpen {
			switch key {
			case "ctrl+c", "q":
				return m, tea.Quit
			case "enter", "esc":
				m.detailOpen = false
			case "j", "down":
				m.moveSelection(1)
			case "k", "up":
				m.moveSelection(-1)
			case "g":
				m.selections[m.focus] = 0
			case "G":
				count := m.sectionRowCount(m.focus)
				if count > 0 {
					m.selections[m.focus] = count - 1
				}
			}
			if m.detailOpen {
				if _, ok := m.selectedRequestEvent(); !ok {
					m.detailOpen = false
				}
			}
			return m, nil
		}
		switch key {
		case "ctrl+c", "q":
			return m, tea.Quit
		case "enter":
			if !m.rowMode {
				if !dashboardSectionInteractive(m.focus) || m.sectionRowCount(m.focus) <= 0 {
					return m, nil
				}
				m.rowMode = true
				m.clampSelection(m.focus)
				return m, nil
			}
			if _, ok := m.selectedRequestEvent(); ok {
				m.detailOpen = true
			}
		case "esc":
			m.rowMode = false
		case "h", "left":
			if !m.rowMode {
				m.moveFocus(-1, 0)
			}
		case "l", "right":
			if !m.rowMode {
				m.moveFocus(1, 0)
			}
		case "k", "up":
			if m.rowMode {
				m.moveSelection(-1)
			} else {
				m.moveFocus(0, -1)
			}
		case "j", "down":
			if m.rowMode {
				m.moveSelection(1)
			} else {
				m.moveFocus(0, 1)
			}
		case "g":
			if m.rowMode {
				m.selections[m.focus] = 0
			}
		case "G":
			if m.rowMode {
				count := m.sectionRowCount(m.focus)
				if count > 0 {
					m.selections[m.focus] = count - 1
				}
			}
		case "tab":
			if !m.rowMode {
				m.moveFocusLinear(1)
			}
		case "shift+tab":
			if !m.rowMode {
				m.moveFocusLinear(-1)
			}
		case "1", "2", "3", "4", "5":
			if index, ok := dashboardRangeIndex(key); ok {
				m.rangeIndex = index
				m.refreshSnapshot()
			}
		case "p", " ":
			m.paused = !m.paused
			if !m.paused {
				m.pollAndRefresh()
				return m, m.runtimeCmd()
			}
		case "r":
			m.pollAndRefresh()
			return m, m.runtimeCmd()
		}
	}
	return m, nil
}

func (m *dashboardModel) handleMouseClick(msg tea.MouseMsg) {
	if msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return
	}
	if m.detailOpen {
		m.detailOpen = false
		return
	}
	width, height := m.normalizedViewSize()
	if msg.X < 0 || msg.X >= width || msg.Y < 2 || msg.Y >= height {
		return
	}
	bodyAvailable := m.bodyAvailable(height)
	bodyIndex := msg.Y - 2
	if bodyIndex < 0 || bodyIndex >= bodyAvailable {
		return
	}
	bodyLine := bodyIndex + m.bodyScrollStart(width, height)
	if bodyLine < 0 || bodyLine >= m.bodyLength(width) {
		return
	}
	panelRow := bodyLine / dashboardPanelHeight
	lineInPanel := bodyLine % dashboardPanelHeight
	section := panelRow
	if dashboardTwoColumns(width) {
		leftWidth := width / 2
		if msg.X < leftWidth {
			section = panelRow * 2
		} else {
			section = panelRow*2 + 1
		}
	}
	if section < 0 || section >= sectionCount {
		return
	}
	wasActive := m.rowMode && m.focus == section
	m.focus = section
	m.rowMode = false
	m.detailOpen = false
	m.clampSelection(section)
	if lineInPanel == 0 || lineInPanel == dashboardPanelHeight-1 {
		return
	}
	contentLine := lineInPanel - 1
	if section != sectionRecentFailures && section != sectionRecentRequests {
		return
	}
	var events []cf.DashboardEvent
	if section == sectionRecentFailures {
		events = m.snapshot.RecentFailures
	} else {
		events = m.snapshot.Recent
	}
	visible := dashboardPanelHeight - 2 - 1
	rowSlot := contentLine - 1
	if rowSlot < 0 || rowSlot >= visible || rowSlot >= len(events) {
		return
	}
	start := 0
	if wasActive {
		selected := clampDashboardIndex(m.selections[section], len(events))
		if selected >= visible {
			start = selected - visible + 1
		}
	}
	index := start + rowSlot
	if index < 0 || index >= len(events) {
		return
	}
	m.selections[section] = index
	m.rowMode = true
	m.detailOpen = true
}

func dashboardDisplayWidth(text string) int {
	return runewidth.StringWidth(text)
}

func dashboardTruncate(text string, width int) string {
	if width <= 0 {
		return ""
	}
	if dashboardDisplayWidth(text) <= width {
		return text
	}
	var b strings.Builder
	used := 0
	for _, r := range text {
		w := runewidth.RuneWidth(r)
		if used+w > width {
			break
		}
		b.WriteRune(r)
		used += w
	}
	return b.String()
}

func dashboardPad(text string, width int) string {
	text = dashboardTruncate(text, width)
	if missing := width - dashboardDisplayWidth(text); missing > 0 {
		return text + strings.Repeat(" ", missing)
	}
	return text
}

func dashboardStyle(text, code string, enabled bool) string {
	if !enabled || code == "" {
		return text
	}
	return code + text + ansiReset
}

func dashboardLineStyleAt(col int, line dashboardContentLine) string {
	styles := make([]string, 0, len(line.segments)+3)
	if line.style != "" {
		styles = append(styles, line.style)
	}
	for _, segment := range line.segments {
		if segment.style != "" && segment.width > 0 && col >= segment.start && col < segment.start+segment.width {
			styles = append(styles, segment.style)
		}
	}
	if line.highlightWidth > 0 && col >= line.highlightStart && col < line.highlightStart+line.highlightWidth {
		styles = append(styles, ansiReverse)
	}
	if line.selected {
		styles = append(styles, ansiReverse)
	}
	return strings.Join(styles, "")
}

// dashboardRenderContentLine applies base, per-cell and selection styles to a
// plain content line. Style changes reset SGR state before emitting the next
// style so reverse-video selection and foreground colors stay intact together.
func dashboardRenderContentLine(line dashboardContentLine, width int, enabled bool) string {
	text := dashboardPad(line.text, width)
	if !enabled || (line.style == "" && len(line.segments) == 0 && line.highlightWidth <= 0 && !line.selected) {
		return text
	}
	var b strings.Builder
	col := 0
	currentStyle := ""
	writeStyle := func(style string) {
		if style == currentStyle {
			return
		}
		if currentStyle != "" {
			b.WriteString(ansiReset)
		}
		if style != "" {
			b.WriteString(style)
		}
		currentStyle = style
	}
	for _, r := range text {
		w := runewidth.RuneWidth(r)
		colForStyle := col
		if w == 0 && col > 0 {
			colForStyle = col - 1
		}
		writeStyle(dashboardLineStyleAt(colForStyle, line))
		b.WriteRune(r)
		col += w
	}
	if currentStyle != "" {
		b.WriteString(ansiReset)
	}
	return b.String()
}

func dashboardStatusStyle(code int) string {
	switch {
	case code == 403:
		return ansiBrightRed + ansiBold
	case code >= 500:
		return ansiBrightRed + ansiBold
	case code >= 400:
		return ansiYellow
	case code >= 300:
		return ansiCyan
	case code >= 200:
		return ansiGreen
	default:
		return ansiGray
	}
}

func dashboardSuccessRateStyle(successes, requests int) string {
	if requests <= 0 {
		return ansiGray
	}
	rate := float64(successes) / float64(requests)
	switch {
	case rate >= 0.9:
		return ansiGreen
	case rate >= 0.5:
		return ansiYellow
	default:
		return ansiBrightRed
	}
}

func dashboardFailureStyle(failures int) string {
	if failures > 0 {
		return ansiBrightRed
	}
	return ansiGreen
}

func dashboardGraphStyle(requests, failures int) string {
	if requests <= 0 {
		return ansiGray
	}
	if failures <= 0 {
		return ansiGreen
	}
	if failures*2 >= requests {
		return ansiBrightRed
	}
	return ansiYellow
}

func dashboardDurationStyle(ms float64) string {
	switch {
	case ms <= 0:
		return ansiGray
	case ms < 1000:
		return ansiGreen
	case ms < 3000:
		return ansiYellow
	default:
		return ansiBrightRed
	}
}

func dashboardSegment(text string, valueStart int, substring, style string, occurrence int) []dashboardTextSegment {
	if substring == "" || style == "" || occurrence < 0 {
		return nil
	}
	searchFrom := 0
	for i := 0; i <= occurrence; i++ {
		index := strings.Index(text[searchFrom:], substring)
		if index < 0 {
			return nil
		}
		index += searchFrom
		if i == occurrence {
			return []dashboardTextSegment{{
				start: valueStart + dashboardDisplayWidth(text[:index]),
				width: dashboardDisplayWidth(substring),
				style: style,
			}}
		}
		searchFrom = index + len(substring)
	}
	return nil
}

func dashboardBarSegments(text string, valueStart int, filledStyle, emptyStyle string) []dashboardTextSegment {
	var segments []dashboardTextSegment
	for _, part := range []struct {
		glyph string
		style string
	}{
		{glyph: "█", style: filledStyle},
		{glyph: "░", style: emptyStyle},
	} {
		if part.style == "" {
			continue
		}
		index := strings.Index(text, part.glyph)
		if index < 0 {
			continue
		}
		count := 0
		for pos := index; strings.HasPrefix(text[pos:], part.glyph); pos += len(part.glyph) {
			count++
		}
		segments = append(segments, dashboardTextSegment{
			start: valueStart + dashboardDisplayWidth(text[:index]),
			width: count * dashboardDisplayWidth(part.glyph),
			style: part.style,
		})
	}
	return segments
}

func dashboardFitWidths(headers []string, rows [][]string, total int) []int {
	if total < len(headers) {
		total = len(headers)
	}
	widths := make([]int, len(headers))
	for i, header := range headers {
		widths[i] = dashboardDisplayWidth(header)
	}
	for _, row := range rows {
		for i, cell := range row {
			if i < len(widths) {
				if w := dashboardDisplayWidth(cell); w > widths[i] {
					widths[i] = w
				}
			}
		}
	}
	available := total - (len(headers) - 1)
	for {
		sum := 0
		for _, w := range widths {
			sum += w
		}
		if sum <= available {
			break
		}
		widest := 0
		for i, w := range widths {
			if widths[widest] < w {
				widest = i
			}
		}
		if widths[widest] <= 3 {
			break
		}
		widths[widest]--
	}
	return widths
}

func dashboardFormatCell(text string, width int) string {
	return dashboardPad(text, width)
}

func dashboardFormatMS(ms float64) string {
	if ms <= 0 {
		return "—"
	}
	if ms < 1000 {
		return fmt.Sprintf("%.0fms", ms)
	}
	return fmt.Sprintf("%.1fs", ms/1000)
}

func dashboardBarWidth(innerWidth int) int {
	width := innerWidth / 5
	if width < 4 {
		width = 4
	}
	if width > 12 {
		width = 12
	}
	return width
}

func dashboardBar(part, total, width int) string {
	if width <= 0 {
		return ""
	}
	filled := 0
	if total > 0 && part > 0 {
		filled = part * width / total
		if filled == 0 {
			filled = 1
		}
		if filled > width {
			filled = width
		}
	}
	return strings.Repeat("█", filled) + strings.Repeat("░", width-filled)
}

func dashboardMaxRequests(stats []cf.DashboardStat) int {
	maxRequests := 0
	for _, stat := range stats {
		if stat.Requests > maxRequests {
			maxRequests = stat.Requests
		}
	}
	return maxRequests
}

func dashboardStatRows(stats []cf.DashboardStat, barWidth int) [][]string {
	maxRequests := dashboardMaxRequests(stats)
	rows := make([][]string, 0, len(stats))
	for _, stat := range stats {
		rows = append(rows, []string{
			stat.Name,
			fmt.Sprintf("%d", stat.Requests),
			fmt.Sprintf("%d", stat.Failures),
			dashboardFormatMS(stat.AvgMS),
			dashboardBar(stat.Requests, maxRequests, barWidth),
		})
	}
	return rows
}

func dashboardFormatTime(ms int64, fullDate bool) string {
	t := time.UnixMilli(ms).UTC()
	if fullDate {
		return t.Format("01-02 15:04")
	}
	return t.Format("15:04:05")
}

type dashboardCellStyleFunc func(row, col int, value string) string

func dashboardTableLines(headers []string, rows [][]string, selected int, active bool, innerWidth, innerHeight int, headerStyle string, cellStyle dashboardCellStyleFunc) []dashboardContentLine {
	lines := make([]dashboardContentLine, innerHeight)
	markerWidth := 2
	contentWidth := innerWidth - markerWidth
	if contentWidth < 4 {
		contentWidth = 4
	}
	widths := dashboardFitWidths(headers, rows, contentWidth)
	formatRow := func(cells []string, marker string, rowIndex int) (string, []dashboardTextSegment) {
		var b strings.Builder
		var segments []dashboardTextSegment
		b.WriteString(marker)
		col := dashboardDisplayWidth(marker)
		for i := range headers {
			if i > 0 {
				b.WriteByte(' ')
				col++
			}
			cell := ""
			if i < len(cells) {
				cell = cells[i]
			}
			padded := dashboardFormatCell(cell, widths[i])
			if cellStyle != nil && rowIndex >= 0 && widths[i] > 0 {
				if style := cellStyle(rowIndex, i, cell); style != "" {
					segments = append(segments, dashboardTextSegment{start: col, width: widths[i], style: style})
				}
			}
			b.WriteString(padded)
			col += widths[i]
		}
		return b.String(), segments
	}
	headerText, _ := formatRow(headers, "  ", -1)
	lines[0] = dashboardContentLine{text: headerText, style: headerStyle}
	if len(rows) == 0 {
		lines[1] = dashboardContentLine{text: dashboardPad("  No requests in this range", innerWidth), style: ansiDim}
		return lines
	}
	visible := innerHeight - 1
	start := 0
	if active {
		if selected < 0 {
			selected = 0
		}
		if selected >= len(rows) {
			selected = len(rows) - 1
		}
		if selected >= visible {
			start = selected - visible + 1
		}
	}
	for i := 0; i < visible && start+i < len(rows); i++ {
		index := start + i
		isSelected := active && index == selected
		marker := "  "
		if isSelected {
			marker = "> "
		}
		text, segments := formatRow(rows[index], marker, index)
		lines[i+1] = dashboardContentLine{
			text:     text,
			selected: isSelected,
			segments: segments,
		}
	}
	return lines
}

func (m *dashboardModel) timelinePanelLines(selected int, active bool, innerWidth, innerHeight int) []dashboardContentLine {
	lines := make([]dashboardContentLine, innerHeight)
	buckets := m.snapshot.Timeline
	if len(buckets) == 0 {
		return lines
	}
	maxRequests := 0
	for _, bucket := range buckets {
		if bucket.Requests > maxRequests {
			maxRequests = bucket.Requests
		}
	}
	cellWidth := 2
	if innerWidth < len(buckets)*cellWidth {
		cellWidth = 1
	}
	chartHeight := innerHeight - 2
	if chartHeight < 1 {
		chartHeight = 1
	}
	scale := fmt.Sprintf("max %d req · █ success ▓ failure", maxRequests)
	var scaleSegments []dashboardTextSegment
	if seg := dashboardSegment(scale, 0, "█ success", ansiGreen+ansiBold, 0); len(seg) > 0 {
		scaleSegments = append(scaleSegments, seg...)
	}
	if seg := dashboardSegment(scale, 0, "▓ failure", ansiBrightRed+ansiBold, 0); len(seg) > 0 {
		scaleSegments = append(scaleSegments, seg...)
	}
	lines[0] = dashboardContentLine{text: scale, segments: scaleSegments}
	selected = clampDashboardIndex(selected, len(buckets))
	selectedCol := selected * cellWidth
	for row := 0; row < chartHeight; row++ {
		level := chartHeight - 1 - row
		var b strings.Builder
		var segments []dashboardTextSegment
		col := 0
		for _, bucket := range buckets {
			height := 0
			if bucket.Requests > 0 && maxRequests > 0 {
				height = (bucket.Requests*chartHeight + maxRequests - 1) / maxRequests
				if height < 1 {
					height = 1
				}
				if height > chartHeight {
					height = chartHeight
				}
			}
			failureHeight := 0
			if bucket.Failures > 0 && maxRequests > 0 {
				failureHeight = (bucket.Failures*chartHeight + maxRequests - 1) / maxRequests
				if failureHeight < 1 {
					failureHeight = 1
				}
				if failureHeight > height {
					failureHeight = height
				}
			}
			cell := strings.Repeat(" ", cellWidth)
			if level < height {
				if level >= height-failureHeight {
					cell = strings.Repeat("▓", cellWidth)
					segments = append(segments, dashboardTextSegment{start: col, width: cellWidth, style: ansiBrightRed + ansiBold})
				} else {
					cell = strings.Repeat("█", cellWidth)
					segments = append(segments, dashboardTextSegment{start: col, width: cellWidth, style: ansiGreen + ansiBold})
				}
			}
			b.WriteString(cell)
			col += cellWidth
		}
		line := dashboardContentLine{text: b.String(), segments: segments}
		if active {
			line.highlightStart = selectedCol
			line.highlightWidth = cellWidth
		}
		lines[1+row] = line
	}
	bucket := buckets[selected]
	marker := "  "
	if active {
		marker = "> "
	}
	fullDate := m.currentRange().Minutes > 1440
	timeText := dashboardFormatTime(bucket.StartUnixMS, fullDate)
	reqText := fmt.Sprintf("req %d", bucket.Requests)
	failText := fmt.Sprintf("fail %d", bucket.Failures)
	avgText := "avg " + dashboardFormatMS(bucket.AvgMS)
	detail := timeText + "  " + reqText + "  " + failText + "  " + avgText
	detailStart := dashboardDisplayWidth(marker)
	var detailSegments []dashboardTextSegment
	detailSegments = append(detailSegments, dashboardTextSegment{start: detailStart, width: dashboardDisplayWidth(timeText), style: ansiBrightMagenta})
	offset := detailStart + dashboardDisplayWidth(timeText+"  ")
	if seg := dashboardSegment(detail, offset, reqText, ansiCyan, 0); len(seg) > 0 {
		detailSegments = append(detailSegments, seg...)
	}
	offset += dashboardDisplayWidth(reqText + "  ")
	if seg := dashboardSegment(detail, offset, failText, dashboardFailureStyle(bucket.Failures), 0); len(seg) > 0 {
		detailSegments = append(detailSegments, seg...)
	}
	offset += dashboardDisplayWidth(failText + "  ")
	if seg := dashboardSegment(detail, offset, avgText, dashboardDurationStyle(bucket.AvgMS), 0); len(seg) > 0 {
		detailSegments = append(detailSegments, seg...)
	}
	last := innerHeight - 1
	if last > chartHeight {
		lines[last] = dashboardContentLine{text: marker + detail, selected: active, segments: detailSegments}
	}
	return lines
}

func clampDashboardIndex(index, count int) int {
	if count <= 0 {
		return 0
	}
	if index < 0 {
		return 0
	}
	if index >= count {
		return count - 1
	}
	return index
}

func (m *dashboardModel) panelContent(section, innerWidth, innerHeight int) []dashboardContentLine {
	selected := m.selections[section]
	active := m.rowMode && section == m.focus
	accent := dashboardSectionColor(section)
	lines := make([]dashboardContentLine, innerHeight)
	plainLine := func(index int, prefix, value, valueStyle string, valueSegments []dashboardTextSegment) {
		if index >= len(lines) {
			return
		}
		marker := "  "
		isSelected := active && index == selected
		if isSelected {
			marker = "> "
		}
		text := marker + prefix + value
		segments := make([]dashboardTextSegment, 0, len(valueSegments)+2)
		if accent != "" && prefix != "" {
			segments = append(segments, dashboardTextSegment{
				start: dashboardDisplayWidth(marker), width: dashboardDisplayWidth(prefix), style: accent,
			})
		}
		valueStart := dashboardDisplayWidth(marker + prefix)
		if valueStyle != "" && value != "" {
			segments = append(segments, dashboardTextSegment{
				start: valueStart, width: dashboardDisplayWidth(value), style: valueStyle,
			})
		}
		for _, segment := range valueSegments {
			segment.start += valueStart
			segments = append(segments, segment)
		}
		lines[index] = dashboardContentLine{
			text:     dashboardPad(text, innerWidth),
			selected: isSelected,
			segments: segments,
		}
	}
	statTable := func(stats []cf.DashboardStat, headers []string, nameStyle func(cf.DashboardStat) string, failCol int) []dashboardContentLine {
		barWidth := dashboardBarWidth(innerWidth)
		rows := dashboardStatRows(stats, barWidth)
		cellStyle := func(row, col int, value string) string {
			if row < 0 || row >= len(stats) {
				return ""
			}
			stat := stats[row]
			switch col {
			case 0:
				if nameStyle != nil {
					return nameStyle(stat)
				}
				return accent + ansiBold
			case failCol:
				return dashboardFailureStyle(stat.Failures)
			case failCol + 1:
				return dashboardDurationStyle(stat.AvgMS)
			case failCol + 2:
				return dashboardGraphStyle(stat.Requests, stat.Failures)
			case 1:
				return ansiCyan
			default:
				return ""
			}
		}
		return dashboardTableLines(headers, rows, selected, active, innerWidth, innerHeight, accent+ansiBold, cellStyle)
	}
	switch section {
	case sectionOverview:
		snap := m.snapshot
		successRate := "—"
		if snap.Requests > 0 {
			successRate = fmt.Sprintf("%.1f%% (%d/%d)", float64(snap.Successes)/float64(snap.Requests)*100, snap.Successes, snap.Requests)
		}
		successBar := dashboardBar(snap.Successes, snap.Requests, 8)
		failureBar := dashboardBar(snap.Failures, snap.Requests, 8)
		rateStyle := dashboardSuccessRateStyle(snap.Successes, snap.Requests)
		failureStyle := dashboardFailureStyle(snap.Failures)
		plainLine(0, "Requests      ", fmt.Sprintf("%d", snap.Requests), ansiBrightCyan+ansiBold, nil)
		plainLine(1, "Success rate  ", "["+successBar+"] "+successRate, rateStyle,
			dashboardBarSegments(successBar, 1, ansiGreen, ansiGray))
		plainLine(2, "Failures      ", "["+failureBar+"] "+fmt.Sprintf("%d", snap.Failures), failureStyle,
			dashboardBarSegments(failureBar, 1, failureStyle, ansiGray))
		plainLine(3, "Avg / max     ", dashboardFormatMS(snap.AverageMS)+" / "+dashboardFormatMS(snap.MaximumMS), ansiYellow, nil)
		plainLine(4, "Retained      ", fmt.Sprintf("%d events · %s", snap.RetainedEvents, m.currentRange().Label), ansiBrightBlue, nil)
	case sectionRuntime:
		server := "disabled"
		serverStyle := ansiGray
		switch {
		case m.runtimeLoaded && m.runtime.Online:
			server = "online · " + m.runtime.URL
			serverStyle = ansiGreen + ansiBold
		case m.runtimeLoaded:
			server = "offline · " + m.runtime.URL
			serverStyle = ansiBrightRed + ansiBold
		case m.runtimeFn != nil:
			server = "connecting…"
			serverStyle = ansiYellow
		}
		plainLine(0, "Server        ", server, serverStyle, nil)
		if m.runtimeLoaded && m.runtime.Online {
			barWidth := 6
			if innerWidth < 46 {
				barWidth = 4
			}
			poolBar := dashboardBar(m.runtime.BrowsersAvailable, m.runtime.BrowsersTotal, barWidth)
			pool := "[" + poolBar + "] " +
				fmt.Sprintf("%d/%d available", m.runtime.BrowsersAvailable, m.runtime.BrowsersTotal)
			extra := ""
			if m.runtime.BrowsersBusy > 0 {
				extra += fmt.Sprintf(" · busy %d", m.runtime.BrowsersBusy)
			}
			if m.runtime.BrowsersRestarting > 0 {
				extra += fmt.Sprintf(" · restart %d", m.runtime.BrowsersRestarting)
			}
			if extra != "" && 2+dashboardDisplayWidth("Browser pool  ")+dashboardDisplayWidth(pool+extra) <= innerWidth {
				pool += extra
			} else if extra != "" && m.runtime.BrowsersBusy > 0 {
				busy := fmt.Sprintf(" · busy %d", m.runtime.BrowsersBusy)
				if 2+dashboardDisplayWidth("Browser pool  ")+dashboardDisplayWidth(pool+busy) <= innerWidth {
					pool += busy
				}
			}
			poolStyle := ansiGreen
			filledStyle := ansiGreen
			if m.runtime.BrowsersAvailable <= 0 {
				poolStyle = ansiYellow
				filledStyle = ansiYellow
			}
			plainLine(1, "Browser pool  ", pool, poolStyle,
				dashboardBarSegments(poolBar, 1, filledStyle, ansiGray))
			plainLine(2, "Cache         ", fmt.Sprintf("%d entries · %d hostnames", m.runtime.CacheEntries, m.runtime.CacheHostnames), ansiCyan, nil)
		} else {
			plainLine(1, "Browser pool  ", "—", ansiGray, nil)
			plainLine(2, "Cache         ", "—", ansiGray, nil)
		}
		history := m.opts.HistoryFile
		historyStyle := ansiBrightBlue
		if m.historyErr != "" {
			history = m.historyErr
			historyStyle = ansiBrightRed
		}
		plainLine(3, "History       ", fmt.Sprintf("%s · %d events", history, m.snapshot.RetainedEvents), historyStyle, nil)
		mode := "LIVE"
		modeStyle := ansiGreen + ansiBold
		if m.paused {
			mode = "PAUSED"
			modeStyle = ansiYellow + ansiBold
		}
		plainLine(4, "Playback      ", fmt.Sprintf("%s · refresh %s", mode, m.refreshInterval.String()), modeStyle, nil)
	case sectionTimeline:
		return m.timelinePanelLines(selected, active, innerWidth, innerHeight)
	case sectionSources:
		return statTable(m.snapshot.Sources, []string{"Source", "Req", "Fail", "Avg", "Graph"}, nil, 2)
	case sectionFailures:
		barWidth := dashboardBarWidth(innerWidth)
		stats := m.snapshot.Categories
		rows := make([][]string, 0, len(stats))
		maxCount := dashboardMaxRequests(stats)
		for _, stat := range stats {
			rows = append(rows, []string{
				stat.Name,
				fmt.Sprintf("%d", stat.Requests),
				dashboardFormatMS(stat.AvgMS),
				dashboardFormatMS(stat.MaxMS),
				dashboardBar(stat.Requests, maxCount, barWidth),
			})
		}
		cellStyle := func(row, col int, value string) string {
			if row < 0 || row >= len(stats) {
				return ""
			}
			stat := stats[row]
			switch col {
			case 0:
				return accent + ansiBold
			case 1:
				return ansiBrightRed + ansiBold
			case 2:
				return ansiYellow
			case 3:
				return ansiBrightYellow
			case 4:
				return dashboardGraphStyle(stat.Requests, stat.Failures)
			}
			return ""
		}
		return dashboardTableLines([]string{"Cause", "Count", "Avg", "Max", "Graph"}, rows, selected, active, innerWidth, innerHeight, accent+ansiBold, cellStyle)
	case sectionStatuses:
		return statTable(m.snapshot.Statuses, []string{"Status", "Req", "Fail", "Avg", "Graph"}, func(stat cf.DashboardStat) string {
			code := 0
			if _, err := fmt.Sscanf(stat.Name, "%d", &code); err == nil {
				return dashboardStatusStyle(code)
			}
			return ansiGray
		}, 2)
	case sectionDomains:
		return statTable(m.snapshot.Domains, []string{"Domain", "Req", "Fail", "Avg", "Graph"}, nil, 2)
	case sectionCommands:
		return statTable(m.snapshot.Commands, []string{"Command", "Req", "Fail", "Avg", "Graph"}, nil, 2)
	case sectionRecentFailures:
		events := m.snapshot.RecentFailures
		rows := make([][]string, 0, len(events))
		for _, event := range events {
			rows = append(rows, []string{
				dashboardFormatTime(event.TimestampUnixMS, false),
				event.Source, fmt.Sprintf("%d", event.Status), event.Domain, dashboardFormatMS(event.DurationMS),
			})
		}
		cellStyle := func(row, col int, value string) string {
			if row < 0 || row >= len(events) {
				return ""
			}
			event := events[row]
			switch col {
			case 0:
				return ansiGray
			case 1:
				return ansiYellow
			case 2:
				return dashboardStatusStyle(event.Status)
			case 3:
				return ansiBrightRed + ansiBold
			case 4:
				return dashboardDurationStyle(event.DurationMS)
			}
			return ""
		}
		return dashboardTableLines([]string{"Time", "Source", "Status", "Domain", "Dur"}, rows, selected, active, innerWidth, innerHeight, accent+ansiBold, cellStyle)
	case sectionRecentRequests:
		events := m.snapshot.Recent
		rows := make([][]string, 0, len(events))
		for _, event := range events {
			source := event.Source
			if event.Command != "" {
				source += "/" + event.Command
			}
			rows = append(rows, []string{
				dashboardFormatTime(event.TimestampUnixMS, false),
				event.Method, source, fmt.Sprintf("%d", event.Status), event.Domain, dashboardFormatMS(event.DurationMS),
			})
		}
		cellStyle := func(row, col int, value string) string {
			if row < 0 || row >= len(events) {
				return ""
			}
			event := events[row]
			switch col {
			case 0:
				return ansiGray
			case 1:
				return ansiBrightBlue + ansiBold
			case 2:
				return accent
			case 3:
				if !event.Success && event.Status < 400 {
					return ansiBrightRed + ansiBold
				}
				return dashboardStatusStyle(event.Status)
			case 4:
				return ansiBrightCyan
			case 5:
				return dashboardDurationStyle(event.DurationMS)
			}
			return ""
		}
		return dashboardTableLines([]string{"Time", "Method", "Source/Command", "Status", "Domain", "Dur"}, rows, selected, active, innerWidth, innerHeight, accent+ansiBold, cellStyle)
	}
	return lines
}

func dashboardTwoColumns(width int) bool {
	return width >= 100
}

func (m *dashboardModel) normalizedViewSize() (int, int) {
	width := m.width
	if width < 20 {
		width = 20
	}
	height := m.height
	if height < 10 {
		height = 10
	}
	return width, height
}

func (m *dashboardModel) bodyAvailable(height int) int {
	available := height - 5
	if available < 1 {
		available = 1
	}
	return available
}

func (m *dashboardModel) bodyLength(width int) int {
	if dashboardTwoColumns(width) {
		return (sectionCount / 2) * dashboardPanelHeight
	}
	return sectionCount * dashboardPanelHeight
}

func (m *dashboardModel) bodyScrollStart(width, height int) int {
	total := m.bodyLength(width)
	available := m.bodyAvailable(height)
	if total <= available {
		return 0
	}
	focusRow := m.focus
	if dashboardTwoColumns(width) {
		focusRow = m.focus / 2
	}
	start := focusRow*dashboardPanelHeight - (available-dashboardPanelHeight)/2
	if start < 0 {
		start = 0
	}
	maxStart := total - available
	if maxStart < 0 {
		maxStart = 0
	}
	if start > maxStart {
		start = maxStart
	}
	return start
}

type dashboardDetailField struct {
	label string
	value string
	style string
}

func dashboardFormatBytes(bytes int) string {
	if bytes < 0 {
		bytes = 0
	}
	switch {
	case bytes >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(bytes)/float64(1<<20))
	case bytes >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(bytes)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}

func dashboardFormatFullTime(ms int64) string {
	if ms <= 0 {
		return "—"
	}
	return time.UnixMilli(ms).UTC().Format("2006-01-02 15:04:05 UTC")
}

func dashboardCategoryStyle(category string) string {
	switch strings.ToLower(strings.TrimSpace(category)) {
	case cf.DashboardCategorySuccess:
		return ansiGreen
	case cf.DashboardCategoryHTTP:
		return ansiYellow
	case "":
		return ansiGray
	default:
		return ansiBrightRed
	}
}

func dashboardSeverityStyle(severity string) string {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case cf.DashboardSeverityError:
		return ansiBrightRed
	case cf.DashboardSeverityWarning:
		return ansiYellow
	default:
		return ansiGray
	}
}

func (m *dashboardModel) requestDetailFields(event cf.DashboardEvent) []dashboardDetailField {
	orDash := func(value string) string {
		value = strings.TrimSpace(value)
		if value == "" {
			return "—"
		}
		return value
	}
	result := "success"
	if !event.Success {
		result = "failure"
	}
	statusStyle := dashboardStatusStyle(event.Status)
	if !event.Success && event.Status < 400 {
		statusStyle = ansiBrightRed + ansiBold
	}
	accent := dashboardSectionColor(m.focus)
	return []dashboardDetailField{
		{label: "Time", value: dashboardFormatFullTime(event.TimestampUnixMS), style: ansiBrightMagenta},
		{label: "Request ID", value: orDash(event.RequestID), style: ansiGray},
		{label: "Method", value: orDash(event.Method), style: ansiBrightBlue + ansiBold},
		{label: "Source", value: orDash(event.Source), style: accent},
		{label: "Command", value: orDash(event.Command), style: accent},
		{label: "Domain", value: orDash(event.Domain), style: ansiBrightCyan},
		{label: "Status", value: fmt.Sprintf("%d · %s", event.Status, result), style: statusStyle},
		{label: "Duration", value: dashboardFormatMS(event.DurationMS), style: dashboardDurationStyle(event.DurationMS)},
		{label: "Bytes", value: dashboardFormatBytes(event.Bytes), style: ansiCyan},
		{label: "Outcome", value: orDash(event.Category), style: dashboardCategoryStyle(event.Category)},
		{label: "Severity", value: orDash(event.Severity), style: dashboardSeverityStyle(event.Severity)},
	}
}

func (m *dashboardModel) renderDetailPopup(width, maxHeight int) []string {
	event, ok := m.selectedRequestEvent()
	if !ok || width < 4 || maxHeight < 1 {
		return nil
	}
	borderColor := dashboardSectionColor(m.focus) + ansiBold
	if maxHeight < 3 {
		return []string{dashboardStyle(dashboardPad(" Request details", width), borderColor, m.color)}
	}
	const title = "Request details"
	const labelWidth = 10
	fields := m.requestDetailFields(event)
	maxContent := maxHeight - 2
	if maxContent > len(fields) {
		maxContent = len(fields)
	}
	if maxContent < 0 {
		maxContent = 0
	}
	maxTitle := width - 5
	if maxTitle < 1 {
		maxTitle = 1
	}
	shownTitle := dashboardTruncate(title, maxTitle)
	fill := width - 5 - dashboardDisplayWidth(shownTitle)
	if fill < 0 {
		fill = 0
	}
	innerWidth := width - 2
	topPlain := dashboardPad("╭─ "+shownTitle+" "+strings.Repeat("─", fill)+"╮", width)
	lines := make([]string, 0, maxContent+2)
	lines = append(lines, dashboardStyle(topPlain, borderColor, m.color))
	side := dashboardStyle("│", borderColor, m.color)
	accent := dashboardSectionColor(m.focus)
	for _, field := range fields[:maxContent] {
		text := fmt.Sprintf("  %-*s  %s", labelWidth, field.label, field.value)
		segments := []dashboardTextSegment{
			{dashboardDisplayWidth("  "), labelWidth, accent},
		}
		valueStart := dashboardDisplayWidth(fmt.Sprintf("  %-*s  ", labelWidth, field.label))
		if field.style != "" && field.value != "" {
			segments = append(segments, dashboardTextSegment{
				start: valueStart,
				width: dashboardDisplayWidth(field.value),
				style: field.style,
			})
		}
		line := dashboardContentLine{
			text:     dashboardPad(text, innerWidth),
			segments: segments,
		}
		lines = append(lines, side+dashboardRenderContentLine(line, innerWidth, m.color)+side)
	}
	bottomPlain := dashboardPad("╰"+strings.Repeat("─", width-2)+"╯", width)
	lines = append(lines, dashboardStyle(bottomPlain, borderColor, m.color))
	return lines
}

func (m *dashboardModel) renderPanel(section, width, height int) []string {
	if width < 4 {
		width = 4
	}
	title := dashboardSectionTitles[section]
	if section == m.focus {
		title = "▸ " + title
	}
	if m.rowMode && section == m.focus {
		title += " · rows"
	}
	maxTitle := width - 5
	if maxTitle < 1 {
		maxTitle = 1
	}
	title = dashboardTruncate(title, maxTitle)
	fill := width - 5 - dashboardDisplayWidth(title)
	if fill < 0 {
		fill = 0
	}
	borderColor := dashboardSectionColor(section)
	if section == m.focus {
		borderColor += ansiBold
	}
	topPlain := "╭─ " + title + " " + strings.Repeat("─", fill) + "╮"
	topPlain = dashboardPad(topPlain, width)
	lines := make([]string, 0, height)
	lines = append(lines, dashboardStyle(topPlain, borderColor, m.color))
	innerHeight := height - 2
	innerWidth := width - 2
	content := m.panelContent(section, innerWidth, innerHeight)
	side := dashboardStyle("│", borderColor, m.color)
	for i := 0; i < innerHeight; i++ {
		line := dashboardContentLine{text: dashboardPad("", innerWidth)}
		if i < len(content) {
			line = content[i]
		}
		text := dashboardRenderContentLine(line, innerWidth, m.color)
		lines = append(lines, side+text+side)
	}
	lines = append(lines, dashboardStyle("╰"+strings.Repeat("─", width-2)+"╯", borderColor, m.color))
	return lines
}

func (m *dashboardModel) View() string {
	width, height := m.normalizedViewSize()
	rangeLabel := m.currentRange().Label
	stateLabel := "LIVE"
	if m.paused {
		stateLabel = "PAUSED"
	}
	updated := ""
	if !m.updatedAt.IsZero() {
		updated = " · updated " + m.updatedAt.UTC().Format("15:04:05") + " UTC"
	}
	headerPlain := fmt.Sprintf("GoAndBypassCloudflare request dashboard · range %s · %s%s · focus %s",
		rangeLabel, stateLabel, updated, dashboardSectionTitles[m.focus])
	header := dashboardStyle(dashboardPad(headerPlain, width), ansiBold, m.color)
	separator := dashboardStyle(strings.Repeat("─", width), ansiGray, m.color)

	bodyAvailable := m.bodyAvailable(height)
	var body []string
	if dashboardTwoColumns(width) {
		leftWidth := width / 2
		rightWidth := width - leftWidth
		for row := 0; row < sectionCount/2; row++ {
			left := m.renderPanel(row*2, leftWidth, dashboardPanelHeight)
			right := m.renderPanel(row*2+1, rightWidth, dashboardPanelHeight)
			for i := 0; i < len(left) && i < len(right); i++ {
				body = append(body, left[i]+right[i])
			}
		}
	} else {
		for section := 0; section < sectionCount; section++ {
			body = append(body, m.renderPanel(section, width, dashboardPanelHeight)...)
		}
	}
	if len(body) > bodyAvailable {
		start := m.bodyScrollStart(width, height)
		body = body[start : start+bodyAvailable]
	} else {
		for len(body) < bodyAvailable {
			body = append(body, "")
		}
	}
	if m.detailOpen {
		if _, ok := m.selectedRequestEvent(); ok {
			popupWidth := 72
			if width-4 < popupWidth {
				popupWidth = width - 4
			}
			if popupWidth < 4 {
				popupWidth = width
			}
			if popupWidth > width {
				popupWidth = width
			}
			popup := m.renderDetailPopup(popupWidth, bodyAvailable)
			if len(popup) > bodyAvailable {
				popup = popup[:bodyAvailable]
			}
			if len(popup) > 0 {
				centered := make([]string, bodyAvailable)
				for i := range centered {
					centered[i] = strings.Repeat(" ", width)
				}
				top := (bodyAvailable - len(popup)) / 2
				left := (width - popupWidth) / 2
				right := width - popupWidth - left
				for i, line := range popup {
					row := top + i
					if row < 0 || row >= len(centered) {
						continue
					}
					centered[row] = strings.Repeat(" ", left) + line + strings.Repeat(" ", right)
				}
				body = centered
			}
		}
	}
	help1 := "h/l ←/→ left/right · j/k ↑/↓ up/down · Enter rows: timeline/requests"
	if m.detailOpen {
		help1 = "Enter/Esc close request details · j/k ↑/↓ browse requests · g/G first/last"
	} else if m.rowMode {
		if m.focus == sectionTimeline {
			help1 = "j/k ↑/↓ buckets · g/G first/last · Esc back to sections"
		} else {
			help1 = "j/k ↑/↓ requests · Enter open details · g/G first/last · Esc back to sections"
		}
	} else if dashboardSectionInteractive(m.focus) {
		if m.focus == sectionTimeline {
			help1 = "h/l ←/→ left/right · j/k ↑/↓ up/down · Enter browse buckets"
		} else {
			help1 = "h/l ←/→ left/right · j/k ↑/↓ up/down · Enter browse request rows"
		}
	}
	help2 := "1-5 range (15m 1h 24h 7d 30d) · p/space pause · r refresh · q/ctrl+c quit"
	footer := []string{
		dashboardStyle(strings.Repeat("─", width), ansiGray, m.color),
		dashboardStyle(dashboardPad(help1, width), ansiGray, m.color),
		dashboardStyle(dashboardPad(help2, width), ansiGray, m.color),
	}
	lines := make([]string, 0, len(body)+5)
	lines = append(lines, header, separator)
	lines = append(lines, body...)
	lines = append(lines, footer...)
	if len(lines) > height {
		lines = lines[:height]
	}
	return strings.Join(lines, "\n")
}
