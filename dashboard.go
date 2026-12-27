package goandbypasscloudflare

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultDashboardHistoryMaxBytes and friends bound the on-disk dashboard history.
	DefaultDashboardHistoryMaxBytes      int64 = 50 << 20
	DefaultDashboardHistoryRetention           = 30 * 24 * time.Hour
	DefaultDashboardHistoryMaxEvents           = 50000
	DefaultDashboardHistoryBufferSize          = 4096
	DefaultDashboardHistoryFlushInterval       = 500 * time.Millisecond
	dashboardTimelineBuckets                   = 24
	dashboardRecentLimit                       = 100
	dashboardRecentFailureLimit                = 50
)

// Dashboard failure categories and severities used for grouping.
const (
	DashboardCategorySuccess  = "success"
	DashboardCategoryBlocked  = "blocked"
	DashboardCategoryTimeout  = "timeout"
	DashboardCategoryCapacity = "capacity"
	DashboardCategoryNetwork  = "network"
	DashboardCategoryHTTP     = "http"
	DashboardCategoryInternal = "internal"

	DashboardSeverityError   = "error"
	DashboardSeverityWarning = "warning"
)

// Dashboard cache outcomes persisted with request events.
const (
	DashboardCacheHit      = "hit"
	DashboardCacheMiss     = "miss"
	DashboardCacheDisabled = "disabled"
)

// DashboardEvent is the privacy-safe metadata persisted for a completed request.
// It stores a sanitized request URL (credentials stripped and sensitive query
// values redacted) but never headers, cookies, request/response bodies or raw errors.
type DashboardEvent struct {
	TimestampUnixMS int64   `json:"timestamp"`
	RequestID       string  `json:"requestId,omitempty"`
	Method          string  `json:"method"`
	Source          string  `json:"source"`
	Command         string  `json:"command,omitempty"`
	URL             string  `json:"url,omitempty"`
	Domain          string  `json:"domain,omitempty"`
	Status          int     `json:"status"`
	CacheStatus     string  `json:"cacheStatus,omitempty"`
	CacheSource     string  `json:"cacheSource,omitempty"`
	DurationMS      float64 `json:"durationMs"`
	Bytes           int     `json:"bytes"`
	Success         bool    `json:"success"`
	Category        string  `json:"category"`
	Severity        string  `json:"severity,omitempty"`
}

// DashboardStat is one grouped row in dashboard summaries.
type DashboardStat struct {
	Name      string  `json:"name"`
	Requests  int     `json:"requests"`
	Successes int     `json:"successes"`
	Failures  int     `json:"failures"`
	AvgMS     float64 `json:"avgMs"`
	MaxMS     float64 `json:"maxMs"`
}

// DashboardTimelineBucket is one bucket of the activity timeline.
type DashboardTimelineBucket struct {
	StartUnixMS int64   `json:"start"`
	EndUnixMS   int64   `json:"end"`
	Requests    int     `json:"requests"`
	Successes   int     `json:"successes"`
	Failures    int     `json:"failures"`
	AvgMS       float64 `json:"avgMs"`
	MaxMS       float64 `json:"maxMs"`
}

// DashboardSnapshot is the aggregated view consumed by the TUI.
type DashboardSnapshot struct {
	GeneratedAtUnixMS int64                     `json:"generatedAt"`
	RangeMinutes      int                       `json:"rangeMinutes"`
	RetainedEvents    int                       `json:"retainedEvents"`
	Requests          int                       `json:"requests"`
	Successes         int                       `json:"successes"`
	Failures          int                       `json:"failures"`
	AverageMS         float64                   `json:"averageMs"`
	MaximumMS         float64                   `json:"maximumMs"`
	Sources           []DashboardStat           `json:"sources"`
	Commands          []DashboardStat           `json:"commands"`
	Categories        []DashboardStat           `json:"categories"`
	Severities        []DashboardStat           `json:"severities"`
	Statuses          []DashboardStat           `json:"statuses"`
	Domains           []DashboardStat           `json:"domains"`
	Timeline          []DashboardTimelineBucket `json:"timeline"`
	Recent            []DashboardEvent          `json:"recent"`
	RecentFailures    []DashboardEvent          `json:"recentFailures"`
}

func normalizeDashboardCategory(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func classifyDashboardOutcome(status int, override string) (category, severity string, success bool) {
	if status >= 200 && status < 400 {
		return DashboardCategorySuccess, "", true
	}
	if override = normalizeDashboardCategory(override); override != "" {
		switch override {
		case DashboardCategoryBlocked, DashboardCategoryTimeout, DashboardCategoryCapacity,
			DashboardCategoryNetwork, DashboardCategoryHTTP, DashboardCategoryInternal:
			return override, DashboardSeverityError, false
		}
	}
	switch {
	case status == 403:
		return DashboardCategoryBlocked, DashboardSeverityError, false
	case status == 429 || status == 503:
		return DashboardCategoryCapacity, DashboardSeverityError, false
	case status == 502:
		return DashboardCategoryNetwork, DashboardSeverityError, false
	case status == 408 || status == 504:
		return DashboardCategoryTimeout, DashboardSeverityError, false
	case status >= 500:
		return DashboardCategoryInternal, DashboardSeverityError, false
	case status >= 400:
		return DashboardCategoryHTTP, DashboardSeverityWarning, false
	case status == 0:
		return DashboardCategoryNetwork, DashboardSeverityError, false
	default:
		return DashboardCategoryInternal, DashboardSeverityError, false
	}
}

type dashboardStatAccumulator struct {
	requests  int
	successes int
	failures  int
	totalMS   float64
	maxMS     float64
}

func (a *dashboardStatAccumulator) add(event DashboardEvent) {
	if a == nil {
		return
	}
	a.requests++
	if event.Success {
		a.successes++
	} else {
		a.failures++
	}
	a.totalMS += event.DurationMS
	if event.DurationMS > a.maxMS {
		a.maxMS = event.DurationMS
	}
}

func roundDashboardMS(value float64) float64 {
	return math.Round(value*1000) / 1000
}

func finalizeDashboardStats(group map[string]*dashboardStatAccumulator) []DashboardStat {
	if len(group) == 0 {
		return nil
	}
	out := make([]DashboardStat, 0, len(group))
	for name, acc := range group {
		avg := 0.0
		if acc.requests > 0 {
			avg = acc.totalMS / float64(acc.requests)
		}
		out = append(out, DashboardStat{
			Name:      name,
			Requests:  acc.requests,
			Successes: acc.successes,
			Failures:  acc.failures,
			AvgMS:     roundDashboardMS(avg),
			MaxMS:     roundDashboardMS(acc.maxMS),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		if out[i].Failures != out[j].Failures {
			return out[i].Failures > out[j].Failures
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func addDashboardStat(group map[string]*dashboardStatAccumulator, name string, event DashboardEvent) {
	if name == "" {
		return
	}
	acc := group[name]
	if acc == nil {
		acc = &dashboardStatAccumulator{}
		group[name] = acc
	}
	acc.add(event)
}

// dashboardTimelineWindow chooses fixed, clock-aligned timeline buckets for the
// standard dashboard ranges. Unknown ranges fall back to 24 aligned buckets.
func dashboardTimelineWindow(rangeMinutes int) (bucketCount int, bucketWidthMS int64) {
	switch rangeMinutes {
	case 15:
		return 15, int64(time.Minute / time.Millisecond)
	case 60:
		return 12, int64((5 * time.Minute) / time.Millisecond)
	case 1440:
		return 24, int64(time.Hour / time.Millisecond)
	case 7 * 1440:
		return 28, int64((6 * time.Hour) / time.Millisecond)
	case 30 * 1440:
		return 30, int64((24 * time.Hour) / time.Millisecond)
	default:
		minutesPerBucket := int(math.Ceil(float64(rangeMinutes) / float64(dashboardTimelineBuckets)))
		if minutesPerBucket < 1 {
			minutesPerBucket = 1
		}
		return dashboardTimelineBuckets, int64(time.Duration(minutesPerBucket) * time.Minute / time.Millisecond)
	}
}

// BuildDashboardSnapshot aggregates safe request events within the requested
// window and returns deterministic grouped stats, a timeline and recent rows.
func BuildDashboardSnapshot(events []DashboardEvent, rangeMinutes int, now time.Time) DashboardSnapshot {
	if rangeMinutes <= 0 {
		rangeMinutes = 60
	}
	if now.IsZero() {
		now = time.Now()
	}
	nowMS := now.UnixMilli()
	bucketCount, bucketWidthMS := dashboardTimelineWindow(rangeMinutes)
	// Align bucket boundaries to fixed multiples of the bucket width so the
	// timeline labels and bars advance one bucket at a time instead of sliding
	// on every refresh tick.
	endMS := (nowMS/bucketWidthMS + 1) * bucketWidthMS
	startMS := endMS - int64(bucketCount)*bucketWidthMS
	snapshot := DashboardSnapshot{
		GeneratedAtUnixMS: nowMS,
		RangeMinutes:      rangeMinutes,
		RetainedEvents:    len(events),
		Timeline:          make([]DashboardTimelineBucket, bucketCount),
	}
	for i := range snapshot.Timeline {
		bucketStart := startMS + int64(i)*bucketWidthMS
		snapshot.Timeline[i] = DashboardTimelineBucket{
			StartUnixMS: bucketStart,
			EndUnixMS:   bucketStart + bucketWidthMS,
		}
	}

	sources := map[string]*dashboardStatAccumulator{}
	commands := map[string]*dashboardStatAccumulator{}
	categories := map[string]*dashboardStatAccumulator{}
	severities := map[string]*dashboardStatAccumulator{}
	statuses := map[string]*dashboardStatAccumulator{}
	domains := map[string]*dashboardStatAccumulator{}
	var filtered []DashboardEvent
	var totalMS float64
	for _, event := range events {
		if event.TimestampUnixMS < startMS || event.TimestampUnixMS >= endMS {
			continue
		}
		filtered = append(filtered, event)
		snapshot.Requests++
		if event.Success {
			snapshot.Successes++
		} else {
			snapshot.Failures++
		}
		totalMS += event.DurationMS
		if event.DurationMS > snapshot.MaximumMS {
			snapshot.MaximumMS = event.DurationMS
		}
		source := event.Source
		if source == "" {
			source = "unknown"
		}
		addDashboardStat(sources, source, event)
		if event.Command != "" {
			addDashboardStat(commands, event.Command, event)
		}
		if !event.Success {
			category := normalizeDashboardCategory(event.Category)
			if category == "" || category == DashboardCategorySuccess {
				category, _, _ = classifyDashboardOutcome(event.Status, "")
			}
			addDashboardStat(categories, category, event)
			if sev := normalizeDashboardCategory(event.Severity); sev != "" {
				addDashboardStat(severities, sev, event)
			}
		}
		addDashboardStat(statuses, strconv.Itoa(event.Status), event)
		if event.Domain != "" {
			addDashboardStat(domains, event.Domain, event)
		}
		if bucketWidthMS > 0 {
			index := int((event.TimestampUnixMS - startMS) / bucketWidthMS)
			if index < 0 {
				index = 0
			}
			if index >= bucketCount {
				index = bucketCount - 1
			}
			bucket := &snapshot.Timeline[index]
			bucket.Requests++
			if event.Success {
				bucket.Successes++
			} else {
				bucket.Failures++
			}
			bucket.AvgMS += event.DurationMS
			if event.DurationMS > bucket.MaxMS {
				bucket.MaxMS = event.DurationMS
			}
		}
	}
	if snapshot.Requests > 0 {
		snapshot.AverageMS = roundDashboardMS(totalMS / float64(snapshot.Requests))
	}
	snapshot.MaximumMS = roundDashboardMS(snapshot.MaximumMS)
	for i := range snapshot.Timeline {
		bucket := &snapshot.Timeline[i]
		if bucket.Requests > 0 {
			bucket.AvgMS = roundDashboardMS(bucket.AvgMS / float64(bucket.Requests))
		}
		bucket.MaxMS = roundDashboardMS(bucket.MaxMS)
	}
	snapshot.Sources = finalizeDashboardStats(sources)
	snapshot.Commands = finalizeDashboardStats(commands)
	snapshot.Categories = finalizeDashboardStats(categories)
	snapshot.Severities = finalizeDashboardStats(severities)
	snapshot.Statuses = finalizeDashboardStats(statuses)
	snapshot.Domains = finalizeDashboardStats(domains)

	recent := append([]DashboardEvent(nil), filtered...)
	sort.SliceStable(recent, func(i, j int) bool {
		return recent[i].TimestampUnixMS > recent[j].TimestampUnixMS
	})
	if len(recent) > dashboardRecentLimit {
		recent = recent[:dashboardRecentLimit]
	}
	snapshot.Recent = recent
	for _, event := range recent {
		if !event.Success {
			snapshot.RecentFailures = append(snapshot.RecentFailures, event)
			if len(snapshot.RecentFailures) >= dashboardRecentFailureLimit {
				break
			}
		}
	}
	return snapshot
}

// CompactDashboardHistory rewrites a JSONL history file atomically, dropping
// malformed lines, events older than retention, and all but the newest maxEvents.
func CompactDashboardHistory(path string, retention time.Duration, maxEvents int, now time.Time) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var events []DashboardEvent
	cutoff := int64(math.MinInt64)
	if retention > 0 {
		cutoff = now.Add(-retention).UnixMilli()
	}
	reader := bufio.NewReader(file)
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			line = bytes.TrimSpace(line)
			if len(line) > 0 {
				var event DashboardEvent
				if json.Unmarshal(line, &event) == nil && event.TimestampUnixMS >= cutoff {
					events = append(events, event)
				}
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			file.Close()
			return readErr
		}
	}
	if err := file.Close(); err != nil {
		return err
	}
	sort.SliceStable(events, func(i, j int) bool {
		return events[i].TimestampUnixMS < events[j].TimestampUnixMS
	})
	if maxEvents > 0 && len(events) > maxEvents {
		events = events[len(events)-maxEvents:]
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, ".dashboard-history-*.tmp")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	cleanup := func() {
		_ = temp.Close()
		_ = os.Remove(tempName)
	}
	if err := temp.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	writer := bufio.NewWriter(temp)
	for _, event := range events {
		data, err := json.Marshal(event)
		if err != nil {
			cleanup()
			return err
		}
		if _, err := writer.Write(data); err != nil {
			cleanup()
			return err
		}
		if err := writer.WriteByte('\n'); err != nil {
			cleanup()
			return err
		}
	}
	if err := writer.Flush(); err != nil {
		cleanup()
		return err
	}
	if err := temp.Close(); err != nil {
		_ = os.Remove(tempName)
		return err
	}
	if err := os.Rename(tempName, path); err != nil {
		_ = os.Remove(tempName)
		return err
	}
	return nil
}

// DashboardTailer incrementally follows a JSONL dashboard history file.
type DashboardTailer struct {
	path    string
	info    os.FileInfo
	offset  int64
	pending []byte
	events  []DashboardEvent
}

// NewDashboardTailer creates a tailer for path. A missing file is treated as empty.
func NewDashboardTailer(path string) *DashboardTailer {
	return &DashboardTailer{path: path}
}

// Poll reads newly appended complete lines. It resets when the file is replaced
// or truncated and reports whether the visible event list changed.
func (t *DashboardTailer) Poll() (bool, error) {
	info, err := os.Stat(t.path)
	if err != nil {
		if os.IsNotExist(err) {
			if t.info != nil || len(t.events) > 0 {
				t.info = nil
				t.offset = 0
				t.pending = nil
				t.events = nil
				return true, nil
			}
			return false, nil
		}
		return false, err
	}
	before := len(t.events)
	replaced := t.info == nil || !os.SameFile(t.info, info) || info.Size() < t.offset
	if !replaced && info.Size() == t.offset {
		return false, nil
	}
	if replaced {
		t.info = info
		t.offset = 0
		t.pending = nil
		t.events = nil
	} else {
		t.info = info
	}
	file, err := os.Open(t.path)
	if err != nil {
		if os.IsNotExist(err) {
			t.info = nil
			t.offset = 0
			t.pending = nil
			t.events = nil
			return before > 0, nil
		}
		return false, err
	}
	defer file.Close()
	if t.offset > 0 {
		if _, err := file.Seek(t.offset, io.SeekStart); err != nil {
			return false, err
		}
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return false, err
	}
	if len(data) == 0 {
		return before != len(t.events), nil
	}
	t.offset += int64(len(data))
	combined := make([]byte, 0, len(t.pending)+len(data))
	combined = append(combined, t.pending...)
	combined = append(combined, data...)
	for {
		index := bytes.IndexByte(combined, '\n')
		if index < 0 {
			break
		}
		line := bytes.TrimSpace(combined[:index])
		combined = combined[index+1:]
		if len(line) == 0 {
			continue
		}
		var event DashboardEvent
		if json.Unmarshal(line, &event) == nil {
			t.events = append(t.events, event)
		}
	}
	t.pending = append(t.pending[:0], combined...)
	return before != len(t.events), nil
}

// Events returns a copy of the currently loaded events.
func (t *DashboardTailer) Events() []DashboardEvent {
	return append([]DashboardEvent(nil), t.events...)
}

// DashboardRecorderOptions configures the asynchronous history recorder.
type DashboardRecorderOptions struct {
	Path          string
	MaxBytes      int64
	Retention     time.Duration
	MaxEvents     int
	BufferSize    int
	FlushInterval time.Duration
}

// DashboardRecorder asynchronously appends safe request events to JSONL.
// Record never blocks the request path.
type DashboardRecorder struct {
	opts      DashboardRecorderOptions
	file      *os.File
	ch        chan DashboardEvent
	stop      chan struct{}
	wg        sync.WaitGroup
	closeOnce sync.Once
	closeErr  error
	dropped   atomic.Uint64
}

// NewDashboardRecorder opens or creates the history file and starts its writer.
// An empty Path disables dashboard history and returns (nil, nil).
func NewDashboardRecorder(opts DashboardRecorderOptions) (*DashboardRecorder, error) {
	if strings.TrimSpace(opts.Path) == "" {
		return nil, nil
	}
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = DefaultDashboardHistoryMaxBytes
	}
	if opts.Retention <= 0 {
		opts.Retention = DefaultDashboardHistoryRetention
	}
	if opts.MaxEvents <= 0 {
		opts.MaxEvents = DefaultDashboardHistoryMaxEvents
	}
	if opts.BufferSize <= 0 {
		opts.BufferSize = DefaultDashboardHistoryBufferSize
	}
	if opts.FlushInterval <= 0 {
		opts.FlushInterval = DefaultDashboardHistoryFlushInterval
	}
	dir := filepath.Dir(opts.Path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(opts.Path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	recorder := &DashboardRecorder{
		opts: opts,
		file: file,
		ch:   make(chan DashboardEvent, opts.BufferSize),
		stop: make(chan struct{}),
	}
	recorder.wg.Add(1)
	go recorder.run()
	return recorder, nil
}

// Record submits an event without blocking. If the writer buffer is full the
// event is dropped and counted.
func (r *DashboardRecorder) Record(event DashboardEvent) {
	if r == nil {
		return
	}
	select {
	case r.ch <- event:
	default:
		r.dropped.Add(1)
	}
}

// Dropped returns the number of events dropped because the buffer was full.
func (r *DashboardRecorder) Dropped() uint64 {
	if r == nil {
		return 0
	}
	return r.dropped.Load()
}

func (r *DashboardRecorder) run() {
	defer r.wg.Done()
	writer := bufio.NewWriterSize(r.file, 32*1024)
	ticker := time.NewTicker(r.opts.FlushInterval)
	defer ticker.Stop()
	written := int64(0)
	if info, err := r.file.Stat(); err == nil {
		written = info.Size()
	}
	flush := func() {
		_ = writer.Flush()
	}
	writeEvent := func(event DashboardEvent) {
		data, err := json.Marshal(event)
		if err != nil {
			return
		}
		n, err := writer.Write(append(data, '\n'))
		if err == nil {
			written += int64(n)
		}
	}
	maybeCompact := func() {
		if r.opts.MaxBytes <= 0 || written < r.opts.MaxBytes {
			return
		}
		_ = writer.Flush()
		_ = r.file.Close()
		if err := CompactDashboardHistory(r.opts.Path, r.opts.Retention, r.opts.MaxEvents, time.Now()); err == nil {
			if reopened, reopenErr := os.OpenFile(r.opts.Path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); reopenErr == nil {
				r.file = reopened
				writer = bufio.NewWriterSize(r.file, 32*1024)
			}
		}
		if info, err := r.file.Stat(); err == nil {
			written = info.Size()
		} else {
			written = 0
		}
	}
	for {
		select {
		case event := <-r.ch:
			writeEvent(event)
		case <-ticker.C:
			flush()
			maybeCompact()
		case <-r.stop:
			for {
				select {
				case event := <-r.ch:
					writeEvent(event)
				default:
					flush()
					_ = r.file.Close()
					r.closeErr = CompactDashboardHistory(r.opts.Path, r.opts.Retention, r.opts.MaxEvents, time.Now())
					return
				}
			}
		}
	}
}

// Close stops the writer, drains queued events, flushes and compacts the file.
// It is idempotent.
func (r *DashboardRecorder) Close() error {
	if r == nil {
		return nil
	}
	r.closeOnce.Do(func() {
		close(r.stop)
		r.wg.Wait()
	})
	return r.closeErr
}
