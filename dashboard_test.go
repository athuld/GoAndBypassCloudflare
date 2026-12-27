package goandbypasscloudflare

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func dashboardTestEvent(ts time.Time, source, command, domain string, status int, durationMS float64, category, severity string) DashboardEvent {
	return DashboardEvent{
		TimestampUnixMS: ts.UnixMilli(),
		RequestID:       "req-1",
		Method:          "GET",
		Source:          source,
		Command:         command,
		Domain:          domain,
		Status:          status,
		DurationMS:      durationMS,
		Bytes:           123,
		Success:         category == DashboardCategorySuccess,
		Category:        category,
		Severity:        severity,
	}
}

func TestBuildDashboardSnapshotFiltersAndAggregates(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	events := []DashboardEvent{
		dashboardTestEvent(now.Add(-50*time.Minute), "flaresolverr", "request.get", "example.com", 200, 1000, DashboardCategorySuccess, ""),
		dashboardTestEvent(now.Add(-40*time.Minute), "flaresolverr", "request.get", "example.com", 500, 3000, DashboardCategoryTimeout, DashboardSeverityError),
		dashboardTestEvent(now.Add(-20*time.Minute), "html", "", "example.org", 200, 2000, DashboardCategorySuccess, ""),
		dashboardTestEvent(now.Add(-5*time.Minute), "mirror", "", "example.com", 403, 500, DashboardCategoryBlocked, DashboardSeverityError),
		dashboardTestEvent(now.Add(-2*time.Hour), "html", "", "old.example", 200, 100, DashboardCategorySuccess, ""),
	}
	snapshot := BuildDashboardSnapshot(events, 60, now)
	if snapshot.GeneratedAtUnixMS != now.UnixMilli() || snapshot.RangeMinutes != 60 {
		t.Fatalf("snapshot metadata = %+v", snapshot)
	}
	if snapshot.RetainedEvents != 5 || snapshot.Requests != 4 || snapshot.Successes != 2 || snapshot.Failures != 2 {
		t.Fatalf("snapshot counts = %+v", snapshot)
	}
	if snapshot.AverageMS != 1625 || snapshot.MaximumMS != 3000 {
		t.Fatalf("snapshot timings = avg %v max %v", snapshot.AverageMS, snapshot.MaximumMS)
	}
	if len(snapshot.Sources) != 3 || snapshot.Sources[0].Name != "flaresolverr" || snapshot.Sources[0].Requests != 2 || snapshot.Sources[0].Failures != 1 || snapshot.Sources[0].AvgMS != 2000 || snapshot.Sources[0].MaxMS != 3000 {
		t.Fatalf("sources = %+v", snapshot.Sources)
	}
	if len(snapshot.Commands) != 1 || snapshot.Commands[0].Name != "request.get" || snapshot.Commands[0].Requests != 2 {
		t.Fatalf("commands = %+v", snapshot.Commands)
	}
	if len(snapshot.Categories) != 2 || snapshot.Categories[0].Name != "blocked" || snapshot.Categories[1].Name != "timeout" {
		t.Fatalf("categories = %+v", snapshot.Categories)
	}
	if len(snapshot.Severities) != 1 || snapshot.Severities[0].Name != DashboardSeverityError || snapshot.Severities[0].Requests != 2 {
		t.Fatalf("severities = %+v", snapshot.Severities)
	}
	if len(snapshot.Statuses) != 3 || snapshot.Statuses[0].Name != "200" || snapshot.Statuses[0].Requests != 2 {
		t.Fatalf("statuses = %+v", snapshot.Statuses)
	}
	if len(snapshot.Domains) != 2 || snapshot.Domains[0].Name != "example.com" || snapshot.Domains[0].Requests != 3 || snapshot.Domains[0].Failures != 2 || snapshot.Domains[0].AvgMS != 1500 {
		t.Fatalf("domains = %+v", snapshot.Domains)
	}
	if len(snapshot.Timeline) != 12 {
		t.Fatalf("timeline buckets = %d, want 12 five-minute buckets for 1h", len(snapshot.Timeline))
	}
	for i, bucket := range snapshot.Timeline {
		if bucket.EndUnixMS-bucket.StartUnixMS != int64(5*time.Minute/time.Millisecond) {
			t.Fatalf("bucket %d width = %d ms", i, bucket.EndUnixMS-bucket.StartUnixMS)
		}
		if bucket.StartUnixMS%(int64(5*time.Minute/time.Millisecond)) != 0 {
			t.Fatalf("bucket %d not clock-aligned: %+v", i, bucket)
		}
	}
	var timelineRequests, timelineFailures int
	for _, bucket := range snapshot.Timeline {
		timelineRequests += bucket.Requests
		timelineFailures += bucket.Failures
	}
	if timelineRequests != 4 || timelineFailures != 2 {
		t.Fatalf("timeline counts = requests %d failures %d", timelineRequests, timelineFailures)
	}
	if len(snapshot.Recent) != 4 || snapshot.Recent[0].Domain != "example.com" || snapshot.Recent[0].Category != DashboardCategoryBlocked {
		t.Fatalf("recent = %+v", snapshot.Recent)
	}
	if len(snapshot.RecentFailures) != 2 || snapshot.RecentFailures[0].Category != DashboardCategoryBlocked || snapshot.RecentFailures[1].Category != DashboardCategoryTimeout {
		t.Fatalf("recent failures = %+v", snapshot.RecentFailures)
	}
	empty := BuildDashboardSnapshot(nil, 15, now)
	if empty.Requests != 0 || len(empty.Timeline) != 15 {
		t.Fatalf("empty snapshot = %+v", empty)
	}
}

func TestBuildDashboardSnapshotTimelineIsClockAlignedAndStable(t *testing.T) {
	base := time.Date(2026, 12, 27, 12, 0, 7, 0, time.UTC)
	for _, tc := range []struct {
		rangeMinutes int
		buckets      int
		width        time.Duration
	}{
		{15, 15, time.Minute},
		{60, 12, 5 * time.Minute},
		{1440, 24, time.Hour},
		{10080, 28, 6 * time.Hour},
		{43200, 30, 24 * time.Hour},
		{120, dashboardTimelineBuckets, 5 * time.Minute},
	} {
		bucketBase := base.Truncate(tc.width)
		snap := BuildDashboardSnapshot(nil, tc.rangeMinutes, bucketBase)
		if len(snap.Timeline) != tc.buckets {
			t.Fatalf("range %d buckets = %d, want %d", tc.rangeMinutes, len(snap.Timeline), tc.buckets)
		}
		widthMS := int64(tc.width / time.Millisecond)
		for i, bucket := range snap.Timeline {
			if bucket.EndUnixMS-bucket.StartUnixMS != widthMS || bucket.StartUnixMS%widthMS != 0 {
				t.Fatalf("range %d bucket %d misaligned: %+v", tc.rangeMinutes, i, bucket)
			}
			if i > 0 && snap.Timeline[i-1].EndUnixMS != bucket.StartUnixMS {
				t.Fatalf("range %d bucket gap at %d", tc.rangeMinutes, i)
			}
		}
		// Sub-bucket refreshes must not move any boundary.
		for _, offset := range []time.Duration{0, 250 * time.Millisecond, time.Second, tc.width - time.Millisecond} {
			next := BuildDashboardSnapshot(nil, tc.rangeMinutes, bucketBase.Add(offset))
			if next.Timeline[0].StartUnixMS != snap.Timeline[0].StartUnixMS || next.Timeline[len(next.Timeline)-1].EndUnixMS != snap.Timeline[len(snap.Timeline)-1].EndUnixMS {
				t.Fatalf("range %d timeline shifted at offset %s: first=%+v next=%+v",
					tc.rangeMinutes, offset, snap.Timeline[0], next.Timeline[0])
			}
		}
		// Crossing the next clock-aligned boundary advances every bucket by one width.
		advanced := BuildDashboardSnapshot(nil, tc.rangeMinutes, bucketBase.Add(tc.width))
		delta := tc.width.Milliseconds()
		if advanced.Timeline[0].StartUnixMS != snap.Timeline[0].StartUnixMS+delta {
			t.Fatalf("range %d bucket did not advance by %s: got %+v", tc.rangeMinutes, tc.width, advanced.Timeline[0])
		}
	}
	// An event stays in the same bucket for the whole bucket width.
	now := time.Date(2026, 12, 27, 12, 2, 0, 0, time.UTC)
	event := DashboardEvent{TimestampUnixMS: time.Date(2026, 12, 27, 12, 1, 30, 0, time.UTC).UnixMilli(), Source: "html", Status: 200, Success: true, Category: DashboardCategorySuccess}
	first := BuildDashboardSnapshot([]DashboardEvent{event}, 60, now)
	for _, offset := range []time.Duration{0, time.Second, 2 * time.Minute} {
		next := BuildDashboardSnapshot([]DashboardEvent{event}, 60, now.Add(offset))
		firstIndex, nextIndex := -1, -1
		for i := range first.Timeline {
			if first.Timeline[i].Requests > 0 {
				firstIndex = i
			}
			if next.Timeline[i].Requests > 0 {
				nextIndex = i
			}
		}
		if firstIndex < 0 || firstIndex != nextIndex || first.Timeline[firstIndex].StartUnixMS != next.Timeline[nextIndex].StartUnixMS {
			t.Fatalf("event bucket shifted at +%s: %d (%+v) vs %d (%+v)", offset, firstIndex, first.Timeline[firstIndex], nextIndex, next.Timeline[nextIndex])
		}
	}
}

func TestDashboardOutcomeClassification(t *testing.T) {
	cases := []struct {
		status   int
		override string
		category string
		severity string
		success  bool
	}{
		{200, "", DashboardCategorySuccess, "", true},
		{302, "", DashboardCategorySuccess, "", true},
		{403, "", DashboardCategoryBlocked, DashboardSeverityError, false},
		{429, "", DashboardCategoryCapacity, DashboardSeverityError, false},
		{502, "", DashboardCategoryNetwork, DashboardSeverityError, false},
		{503, "", DashboardCategoryCapacity, DashboardSeverityError, false},
		{504, "", DashboardCategoryTimeout, DashboardSeverityError, false},
		{404, "", DashboardCategoryHTTP, DashboardSeverityWarning, false},
		{500, "", DashboardCategoryInternal, DashboardSeverityError, false},
		{500, DashboardCategoryBlocked, DashboardCategoryBlocked, DashboardSeverityError, false},
		{500, DashboardCategoryTimeout, DashboardCategoryTimeout, DashboardSeverityError, false},
	}
	for _, tc := range cases {
		category, severity, success := classifyDashboardOutcome(tc.status, tc.override)
		if category != tc.category || severity != tc.severity || success != tc.success {
			t.Errorf("classify(%d, %q) = %s/%s/%v, want %s/%s/%v",
				tc.status, tc.override, category, severity, success, tc.category, tc.severity, tc.success)
		}
	}
}

func TestDashboardTailerHandlesPartialLinesAndReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.jsonl")
	first := dashboardTestEvent(time.UnixMilli(1000), "html", "", "example.com", 200, 10, DashboardCategorySuccess, "")
	raw, _ := json.Marshal(first)
	partial := raw[:len(raw)/2]
	if err := os.WriteFile(path, partial, 0o600); err != nil {
		t.Fatal(err)
	}
	tailer := NewDashboardTailer(path)
	if changed, err := tailer.Poll(); err != nil || changed || len(tailer.Events()) != 0 {
		t.Fatalf("partial poll changed=%v err=%v events=%d", changed, err, len(tailer.Events()))
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(append(raw[len(raw)/2:], '\n')); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if changed, err := tailer.Poll(); err != nil || !changed || len(tailer.Events()) != 1 {
		t.Fatalf("complete poll changed=%v err=%v events=%d", changed, err, len(tailer.Events()))
	}
	second := dashboardTestEvent(time.UnixMilli(2000), "fetch", "", "example.org", 521, 20, DashboardCategoryInternal, DashboardSeverityError)
	raw2, _ := json.Marshal(second)
	f, _ = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	_, _ = f.Write(append(raw2, '\n'))
	f.Close()
	if changed, err := tailer.Poll(); err != nil || !changed || len(tailer.Events()) != 2 {
		t.Fatalf("append poll changed=%v err=%v events=%d", changed, err, len(tailer.Events()))
	}
	// A non-newline partial tail should stay pending without changing Events.
	f, _ = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	_, _ = f.Write([]byte(`{"timestamp":`))
	f.Close()
	if changed, err := tailer.Poll(); err != nil || changed || len(tailer.Events()) != 2 {
		t.Fatalf("partial tail poll changed=%v err=%v events=%d", changed, err, len(tailer.Events()))
	}
	// Replacing the file (as compaction does) resets the tailer state.
	replacement := filepath.Join(t.TempDir(), "replacement.jsonl")
	third := dashboardTestEvent(time.UnixMilli(3000), "cookies", "", "example.net", 200, 30, DashboardCategorySuccess, "")
	raw3, _ := json.Marshal(third)
	if err := os.WriteFile(replacement, append(raw3, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	if changed, err := tailer.Poll(); err != nil || !changed || len(tailer.Events()) != 1 || tailer.Events()[0].Domain != "example.net" {
		t.Fatalf("replacement poll changed=%v err=%v events=%+v", changed, err, tailer.Events())
	}
	// Returned slices must not alias internal state.
	events := tailer.Events()
	events[0].Domain = "mutated"
	if tailer.Events()[0].Domain != "example.net" {
		t.Fatal("Events() exposed internal slice")
	}
}

func TestDashboardRecorderPersistsCompactsAndTailsLive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "history.jsonl")
	options := DashboardRecorderOptions{
		Path: path, MaxBytes: 1 << 20, Retention: time.Hour, MaxEvents: 2,
		BufferSize: 64, FlushInterval: 10 * time.Millisecond,
	}
	recorder, err := NewDashboardRecorder(options)
	if err != nil {
		t.Fatal(err)
	}
	defer recorder.Close()
	now := time.Now()
	old := dashboardTestEvent(now.Add(-2*time.Hour), "html", "", "old.example", 200, 10, DashboardCategorySuccess, "")
	first := dashboardTestEvent(now.Add(-3*time.Minute), "html", "", "first.example", 200, 20, DashboardCategorySuccess, "")
	recorder.Record(old)
	recorder.Record(first)
	tailer := NewDashboardTailer(path)
	deadline := time.Now().Add(time.Second)
	for len(tailer.Events()) < 2 && time.Now().Before(deadline) {
		if _, err := tailer.Poll(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(tailer.Events()) != 2 {
		t.Fatalf("live tailer events = %+v", tailer.Events())
	}
	second := dashboardTestEvent(now.Add(-2*time.Minute), "fetch", "", "second.example", 200, 30, DashboardCategorySuccess, "")
	third := dashboardTestEvent(now.Add(-1*time.Minute), "fetch", "", "third.example", 200, 40, DashboardCategorySuccess, "")
	recorder.Record(second)
	recorder.Record(third)
	deadline = time.Now().Add(time.Second)
	for len(tailer.Events()) < 4 && time.Now().Before(deadline) {
		if _, err := tailer.Poll(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(tailer.Events()) != 4 {
		t.Fatalf("incremental tailer events = %+v", tailer.Events())
	}
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	if err := recorder.Close(); err != nil {
		t.Fatalf("second Close = %v", err)
	}
	// Close compacts to retention + max event count; newest entries remain.
	reloaded := NewDashboardTailer(path)
	if _, err := reloaded.Poll(); err != nil {
		t.Fatal(err)
	}
	got := reloaded.Events()
	if len(got) != 2 || got[0].Domain != "second.example" || got[1].Domain != "third.example" {
		t.Fatalf("compacted persisted events = %+v", got)
	}
	// Recreate the recorder against the same persisted history.
	recorder2, err := NewDashboardRecorder(options)
	if err != nil {
		t.Fatal(err)
	}
	recorder2.Record(dashboardTestEvent(now.Add(-30*time.Second), "cookies", "", "fourth.example", 200, 50, DashboardCategorySuccess, ""))
	if err := recorder2.Close(); err != nil {
		t.Fatal(err)
	}
	reloaded2 := NewDashboardTailer(path)
	if _, err := reloaded2.Poll(); err != nil {
		t.Fatal(err)
	}
	got = reloaded2.Events()
	if len(got) != 2 || got[0].Domain != "third.example" || got[1].Domain != "fourth.example" {
		t.Fatalf("recreated history = %+v", got)
	}
}

func TestDashboardRecorderConcurrentRecordAndEmptyPath(t *testing.T) {
	if rec, err := NewDashboardRecorder(DashboardRecorderOptions{}); err != nil || rec != nil {
		t.Fatalf("empty path recorder = %v, %v", rec, err)
	}
	path := filepath.Join(t.TempDir(), "history.jsonl")
	recorder, err := NewDashboardRecorder(DashboardRecorderOptions{
		Path: path, MaxEvents: 1000, BufferSize: 512,
		FlushInterval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer recorder.Close()
	var wg sync.WaitGroup
	now := time.Now()
	for worker := 0; worker < 4; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				recorder.Record(dashboardTestEvent(now, "html", "", "example.com", 200, 10, DashboardCategorySuccess, ""))
			}
		}()
	}
	wg.Wait()
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 100 {
		t.Fatalf("persisted lines = %d", len(lines))
	}
	for _, line := range lines {
		var event DashboardEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("invalid persisted line %q: %v", line, err)
		}
	}
}

func TestDashboardRecorderFileBoundsAndRetention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.jsonl")
	now := time.Now()
	lines := []string{
		`not-json`,
	}
	oldRaw, _ := json.Marshal(dashboardTestEvent(now.Add(-48*time.Hour), "html", "", "old.example", 200, 1, DashboardCategorySuccess, ""))
	lines = append(lines, string(oldRaw))
	for i := 0; i < 5; i++ {
		raw, _ := json.Marshal(dashboardTestEvent(now.Add(-time.Duration(5-i)*time.Minute), "html", "", "recent.example", 200, float64(i+1), DashboardCategorySuccess, ""))
		lines = append(lines, string(raw))
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CompactDashboardHistory(path, 24*time.Hour, 3, now); err != nil {
		t.Fatal(err)
	}
	tailer := NewDashboardTailer(path)
	if _, err := tailer.Poll(); err != nil {
		t.Fatal(err)
	}
	got := tailer.Events()
	if len(got) != 3 || got[0].DurationMS != 3 || got[1].DurationMS != 4 || got[2].DurationMS != 5 {
		t.Fatalf("compacted bounds = %+v", got)
	}
}
