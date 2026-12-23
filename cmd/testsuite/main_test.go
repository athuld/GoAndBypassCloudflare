package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestDiscoverTestsAST(t *testing.T) {
	dir := t.TempDir()
	src := `package sample

import "testing"

func TestAlpha(t *testing.T) {}
func TestBeta(t *testing.T) {}
func FuzzGamma(f *testing.F) {}
func ExampleDelta() {}
func helper() {}
func (s suite) TestMethod(t *testing.T) {}
`
	if err := os.WriteFile(filepath.Join(dir, "sample_test.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	locations := discoverTests([]packageInfo{{
		Dir:         dir,
		ImportPath:  "example.com/sample",
		TestGoFiles: []string{"sample_test.go"},
	}})
	for _, name := range []string{"TestAlpha", "TestBeta", "FuzzGamma", "ExampleDelta"} {
		loc, ok := locations[testKey{"example.com/sample", name}]
		if !ok || loc.File != "sample_test.go" || loc.Line <= 0 {
			t.Errorf("missing location for %s: %+v ok=%v", name, loc, ok)
		}
	}
	if _, ok := locations[testKey{"example.com/sample", "helper"}]; ok {
		t.Fatal("helper should not be discovered")
	}
	if _, ok := locations[testKey{"example.com/sample", "TestMethod"}]; ok {
		t.Fatal("method should not be discovered")
	}
}

func TestParseTestEventsAndAggregation(t *testing.T) {
	locations := map[testKey]sourceLocation{
		{"pkg/root", "TestRoot"}:  {File: "root_test.go", Line: 10},
		{"pkg/root", "TestOther"}: {File: "other_test.go", Line: 20},
	}
	events := strings.Join([]string{
		`{"Action":"output","Package":"pkg/root","Test":"TestRoot","Output":"=== RUN   TestRoot\n"}`,
		`{"Action":"run","Package":"pkg/root","Test":"TestRoot"}`,
		`{"Action":"run","Package":"pkg/root","Test":"TestRoot/pass_case"}`,
		`{"Action":"output","Package":"pkg/root","Test":"TestRoot/pass_case","Output":"    --- PASS: TestRoot/pass_case\n"}`,
		`{"Action":"pass","Package":"pkg/root","Test":"TestRoot/pass_case","Elapsed":0.01}`,
		`{"Action":"run","Package":"pkg/root","Test":"TestRoot/fail_case"}`,
		`{"Action":"output","Package":"pkg/root","Test":"TestRoot/fail_case","Output":"    root_test.go:12: boom\n"}`,
		`{"Action":"fail","Package":"pkg/root","Test":"TestRoot/fail_case","Elapsed":0.02}`,
		`{"Action":"fail","Package":"pkg/root","Test":"TestRoot","Elapsed":0.03}`,
		`{"Action":"run","Package":"pkg/root","Test":"TestOther"}`,
		`{"Action":"output","Package":"pkg/root","Test":"TestOther","Output":"skipped detail\n"}`,
		`{"Action":"skip","Package":"pkg/root","Test":"TestOther","Elapsed":0.04}`,
		`{"Action":"run","Package":"pkg/root","Test":"OrphanSub/child"}`,
		`{"Action":"pass","Package":"pkg/root","Test":"OrphanSub/child","Elapsed":0.05}`,
		`{"Action":"output","Package":"pkg/broken","Output":"# pkg/broken [pkg/broken.test]\n"}`,
		`{"Action":"output","Package":"pkg/broken","Output":"build failed\n"}`,
		`{"Action":"fail","Package":"pkg/broken"}`,
		`plain build error line`,
	}, "\n")
	tests, pkgOut, failedPkgs, buildOut := parseTestEvents(strings.NewReader(events), locations)
	if len(tests) == 0 {
		t.Fatal("no tests parsed")
	}
	root := tests[testKey{"pkg/root", "TestRoot"}]
	if root == nil || root.Status != "fail" || root.File != "root_test.go" || root.Line != 10 || root.Elapsed != 0.03 {
		t.Fatalf("root test = %+v", root)
	}
	subPass := tests[testKey{"pkg/root", "TestRoot/pass_case"}]
	if subPass == nil || subPass.Status != "pass" || subPass.File != "root_test.go" || subPass.Parent != "TestRoot" {
		t.Fatalf("pass subtest = %+v", subPass)
	}
	subFail := tests[testKey{"pkg/root", "TestRoot/fail_case"}]
	if subFail == nil || subFail.Status != "fail" || len(subFail.Output) == 0 {
		t.Fatalf("fail subtest = %+v", subFail)
	}
	if len(root.Output) == 0 || !strings.Contains(strings.Join(root.Output, ""), "boom") {
		t.Fatalf("parent did not receive subtest output: %v", root.Output)
	}
	other := tests[testKey{"pkg/root", "TestOther"}]
	if other == nil || other.Status != "skip" || other.File != "other_test.go" || other.Line != 20 {
		t.Fatalf("other test = %+v", other)
	}
	orphanParent := tests[testKey{"pkg/root", "OrphanSub"}]
	if orphanParent == nil || orphanParent.File != unknownFile {
		t.Fatalf("orphan parent = %+v", orphanParent)
	}
	if !failedPkgs["pkg/broken"] || len(pkgOut["pkg/broken"]) != 2 {
		t.Fatalf("failed packages=%v pkgOut=%v", failedPkgs, pkgOut)
	}
	if len(buildOut) < 3 {
		t.Fatalf("build output = %v", buildOut)
	}

	summaries := aggregateByFile(tests)
	rootSummary := summaries["root_test.go"]
	if rootSummary == nil || rootSummary.TopLevel != 1 || rootSummary.Subtests != 2 || rootSummary.Passed != 1 || rootSummary.Failed != 2 || rootSummary.status() != "fail" {
		t.Fatalf("root summary = %+v", rootSummary)
	}
	otherSummary := summaries["other_test.go"]
	if otherSummary == nil || otherSummary.TopLevel != 1 || otherSummary.Skipped != 1 || otherSummary.status() != "skip" {
		t.Fatalf("other summary = %+v", otherSummary)
	}
}

func TestParseCoverageAndFormatters(t *testing.T) {
	dir := t.TempDir()
	profile := filepath.Join(dir, "cover.out")
	content := strings.Join([]string{
		"mode: set",
		"github.com/athuld/GoAndBypassCloudflare/a.go:1.1,2.2 4 1",
		"github.com/athuld/GoAndBypassCloudflare/a.go:3.1,4.2 6 0",
		"github.com/athuld/GoAndBypassCloudflare/cmd/tool/main.go:1.1,1.9 1 1",
		"bad line",
	}, "\n")
	if err := os.WriteFile(profile, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cov, err := parseCoverage(profile, "github.com/athuld/GoAndBypassCloudflare")
	if err != nil {
		t.Fatal(err)
	}
	if cov["a.go"] != [2]int{4, 10} || cov["cmd/tool/main.go"] != [2]int{1, 1} {
		t.Fatalf("coverage = %v", cov)
	}
	if _, err := parseCoverage(filepath.Join(dir, "missing"), "mod"); err == nil {
		t.Fatal("missing profile should error")
	}
	if formatSeconds(0.123) != "0.12s" || formatSeconds(61) != "1.0m" {
		t.Fatal("formatSeconds mismatch")
	}
	if coverageBar(50, 10) != "#####-----" || coverageBar(-1, 10) != "----------" || coverageBar(200, 10) != "##########" {
		t.Fatal("coverageBar mismatch")
	}
	if padRight("abc", 5) != "abc  " || padLeft("7", 3) != "  7" {
		t.Fatal("padding mismatch")
	}
	p := palette{enabled: false}
	if strings.Contains(p.badge("pass"), "\x1b[") || p.badge("pass") != "[PASS]" {
		t.Fatalf("plain badge = %q", p.badge("pass"))
	}
	colored := palette{enabled: true}
	if !strings.Contains(colored.badge("fail"), ansiRed) || !strings.Contains(paintCoveragePct(95, colored), ansiGreen) {
		t.Fatal("colored styles missing ANSI codes")
	}
}

func TestPrintOutputsIncludeFilesCoverageAndFailures(t *testing.T) {
	tests := map[testKey]*testInfo{
		{"pkg", "TestPass"}:     {Package: "pkg", Name: "TestPass", File: "pass_test.go", Line: 5, Status: "pass", Elapsed: 0.1},
		{"pkg", "TestFail"}:     {Package: "pkg", Name: "TestFail", File: "fail_test.go", Line: 12, Status: "fail", Elapsed: 0.2, Output: []string{"=== RUN   TestFail\n", "    fail_test.go:14: boom\n"}},
		{"pkg", "TestFail/sub"}: {Package: "pkg", Name: "TestFail/sub", File: "fail_test.go", Line: 12, Parent: "TestFail", Status: "fail", Output: []string{"    sub failure\n"}},
	}
	summaries := aggregateByFile(tests)
	p := palette{enabled: false}
	var buf bytes.Buffer
	printFileSummaries(&buf, summaries, p)
	printTestDetails(&buf, tests, p)
	printCoverage(&buf, map[string][2]int{"a.go": {8, 10}, "b.go": {1, 10}}, p)
	printFailures(&buf, tests, map[string]bool{"pkg/broken": true}, map[string][]string{"pkg/broken": {"package exploded\n"}}, []string{"build setup"}, p)
	out := buf.String()
	for _, want := range []string{
		"Tests by file",
		"Test results",
		"pass_test.go:5",
		"fail_test.go:12",
		"[FAIL]",
		"Coverage by source file",
		"a.go",
		"b.go",
		"Failure details",
		"boom",
		"Package failed: pkg/broken",
		"build setup",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "sub failure") {
		t.Fatalf("failed subtest output should be covered by parent failure, got:\n%s", out)
	}
}

func TestParseTestEventsLiveCallback(t *testing.T) {
	locations := map[testKey]sourceLocation{
		{"pkg/root", "TestRoot"}:  {File: "root_test.go", Line: 10},
		{"pkg/root", "TestOther"}: {File: "other_test.go", Line: 20},
	}
	events := strings.Join([]string{
		`{"Action":"run","Package":"pkg/root","Test":"TestRoot"}`,
		`{"Action":"run","Package":"pkg/root","Test":"TestRoot/sub"}`,
		`{"Action":"pass","Package":"pkg/root","Test":"TestRoot/sub","Elapsed":0.01}`,
		`{"Action":"fail","Package":"pkg/root","Test":"TestRoot","Elapsed":0.03}`,
		`{"Action":"run","Package":"pkg/root","Test":"TestOther"}`,
		`{"Action":"skip","Package":"pkg/root","Test":"TestOther","Elapsed":0.04}`,
		`{"Action":"fail","Package":"pkg/broken"}`,
	}, "\n")
	type seen struct {
		action, name, file, parent string
		line                       int
		elapsed                    float64
	}
	var got []seen
	parseTestEventsWithCallback(strings.NewReader(events), locations, func(info *testInfo, action string) {
		got = append(got, seen{action, info.Name, info.File, info.Parent, info.Line, info.Elapsed})
	})
	if len(got) != 7 {
		t.Fatalf("callbacks = %+v", got)
	}
	if got[0].action != "run" || got[0].name != "TestRoot" || got[0].file != "root_test.go" || got[0].line != 10 {
		t.Fatalf("first live event = %+v", got[0])
	}
	if got[1].action != "run" || got[1].name != "TestRoot/sub" || got[1].parent != "TestRoot" || got[1].file != "root_test.go" {
		t.Fatalf("subtest live event = %+v", got[1])
	}
	if got[2].action != "pass" || got[2].elapsed != 0.01 || got[3].action != "fail" {
		t.Fatalf("result events = %+v %+v", got[2], got[3])
	}
	if got[4].action != "run" || got[5].action != "skip" || got[5].file != "other_test.go" || got[5].line != 20 {
		t.Fatalf("other events = %+v %+v", got[4], got[5])
	}
	if got[6].action != "fail" || got[6].name != "pkg/broken" || got[6].file != "(package)" {
		t.Fatalf("package fail event = %+v", got[6])
	}
}

func TestPrintLiveEventAndHeader(t *testing.T) {
	p := palette{enabled: false}
	var buf bytes.Buffer
	printLiveEvent(&buf, &testInfo{Package: "pkg", Name: "TestTop", File: "top_test.go", Line: 7, Status: "run"}, "run", p)
	printLiveEvent(&buf, &testInfo{Package: "pkg", Name: "TestTop", File: "top_test.go", Line: 7, Status: "pass", Elapsed: 0.12}, "pass", p)
	printLiveEvent(&buf, &testInfo{Package: "pkg", Name: "TestTop/sub", File: "top_test.go", Line: 7, Parent: "TestTop", Status: "fail", Elapsed: 0.02}, "fail", p)
	printLiveEvent(&buf, &testInfo{Package: "pkg", Name: "TestTop/sub2", File: "top_test.go", Line: 7, Parent: "TestTop", Status: "run"}, "run", p)
	printLiveEvent(&buf, &testInfo{Package: "pkg", Name: "TestSkip", File: "skip_test.go", Line: 3, Status: "skip", Elapsed: 0.01}, "skip", p)
	printLiveEvent(&buf, &testInfo{Package: "pkg/broken", Name: "pkg/broken", File: "(package)", Status: "fail"}, "fail", p)
	printLiveEvent(&buf, nil, "pass", p)
	out := buf.String()
	for _, want := range []string{
		"[RUN ] top_test.go:7  TestTop",
		"[PASS] top_test.go:7  TestTop 0.12s",
		"[FAIL] TestTop/sub 0.02s",
		"[SKIP] skip_test.go:3  TestSkip 0.01s",
		"└─ [FAIL] TestTop/sub",
		"pkg/broken",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("live output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "TestTop/sub2") {
		t.Fatalf("subtest run event should be suppressed:\n%s", out)
	}

	var header bytes.Buffer
	printHeader(&header, p, options{})
	if strings.Contains(header.String(), "live") || strings.Contains(header.String(), "Live") {
		t.Fatalf("default header should not mention live: %q", header.String())
	}
	header.Reset()
	printHeader(&header, p, options{noLive: true, race: true, short: true, failFast: true, noCover: true})
	if !strings.Contains(header.String(), "race") || !strings.Contains(header.String(), "short") ||
		!strings.Contains(header.String(), "failfast") || !strings.Contains(header.String(), "no coverage") {
		t.Fatalf("header flags mismatch: %q", header.String())
	}
	if strings.Contains(header.String(), "no-live") {
		t.Fatalf("header should not mention no-live: %q", header.String())
	}

	colored := palette{enabled: true}
	var colorBuf bytes.Buffer
	printLiveEvent(&colorBuf, &testInfo{Package: "pkg", Name: "TestColor", File: "color_test.go", Line: 9, Status: "pass", Elapsed: 0.5}, "pass", colored)
	if !strings.Contains(colorBuf.String(), ansiGreen) || !strings.Contains(colorBuf.String(), ansiCyan) {
		t.Fatalf("colored live output missing ANSI codes: %q", colorBuf.String())
	}
}

func TestStringListFormattingAndMiscHelpers(t *testing.T) {
	var list stringList
	if list.String() != "" {
		t.Fatalf("empty stringList = %q", list.String())
	}
	if err := list.Set("a"); err != nil {
		t.Fatal(err)
	}
	if err := list.Set("b"); err != nil {
		t.Fatal(err)
	}
	if list.String() != "a,b" {
		t.Fatalf("stringList = %q", list.String())
	}
	if padLeft("12345", 3) != "12345" {
		t.Fatal("padLeft should not truncate long strings")
	}
	p := palette{enabled: false}
	if paintCoveragePct(50, p) != " 50.0%" || paintCoveragePct(75, p) != " 75.0%" || paintCoveragePct(95, p) != " 95.0%" {
		t.Fatal("paintCoveragePct formatting mismatch")
	}
	color := palette{enabled: true}
	if !strings.Contains(paintCoveragePct(50, color), ansiRed) || !strings.Contains(paintCoveragePct(75, color), ansiYellow) {
		t.Fatal("paintCoveragePct color thresholds mismatch")
	}
	_ = stdoutIsTerminal()
	if data, err := runGo("version"); err != nil || len(data) == 0 {
		t.Fatalf("runGo version = %q, %v", data, err)
	}
	if _, err := runGo("definitely-not-a-command"); err == nil {
		t.Fatal("runGo invalid subcommand should fail")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	if _, err := listPackages(); err == nil {
		t.Fatal("listPackages outside a module should fail")
	}
	if modulePath() != "" {
		t.Fatal("modulePath outside a module should be empty")
	}
}

func TestDiscoverTestsSkipsInvalidFilesAndDuplicates(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bad_test.go"), []byte("not valid go"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dup_test.go"), []byte("package sample\nfunc TestDup(t *testing.T) {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	locations := discoverTests([]packageInfo{{
		Dir:         dir,
		ImportPath:  "example.com/dup",
		TestGoFiles: []string{"bad_test.go", "dup_test.go"},
	}})
	if len(locations) != 1 || locations[testKey{"example.com/dup", "TestDup"}].File != "dup_test.go" {
		t.Fatalf("discoverTests = %+v", locations)
	}
}

func TestRunMainWithTemporaryModule(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":                "module example.com/testsuitefixture\n\ngo 1.22\n",
		"lib.go":                "package fixture\n\nfunc Add(a, b int) int { return a + b }\n",
		"examples/noop/main.go": "package main\n\nfunc main() {}\n",
		"pass_test.go": `package fixture

import "testing"

func TestAdd(t *testing.T) {
	if Add(2, 2) != 4 {
		t.Fatal("bad add")
	}
	t.Run("sub", func(t *testing.T) {})
}

func TestSkipped(t *testing.T) {
	t.Skip("skip in fixture")
}
`,
	}
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)

	var out, errBuf bytes.Buffer
	if code := runMain([]string{"--short", "--no-color", "--summary", "--package", "."}, &out, &errBuf); code != 0 {
		t.Fatalf("runMain success = %d stderr=%s stdout=%s", code, errBuf.String(), out.String())
	}
	text := out.String()
	for _, want := range []string{"go test -count=1 ./...", "[PASS]", "[SKIP]", "Tests by file", "pass_test.go", "lib.go", "Coverage by source file", "ALL TESTS PASSED"} {
		if !strings.Contains(text, want) {
			t.Errorf("success output missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Live results") || strings.Contains(text, "live") {
		t.Errorf("success output should not mention live header:\n%s", text)
	}
	if strings.Contains(text, "examples/noop/main.go") {
		t.Errorf("packages without tests should not appear as failed coverage:\n%s", text)
	}

	if err := os.WriteFile(filepath.Join(dir, "fail_test.go"), []byte(`package fixture

import "testing"

func TestFail(t *testing.T) { t.Error("boom failure") }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := runMain([]string{"--short", "--fail-fast", "--no-live", "--no-cover", "--no-color", "--package", "."}, &out, &errBuf); code == 0 {
		t.Fatalf("runMain failure returned 0; stdout=%s", out.String())
	}
	text = out.String()
	for _, want := range []string{"[FAIL]", "Failure details", "boom failure", "FAILURES DETECTED"} {
		if !strings.Contains(text, want) {
			t.Errorf("failure output missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Live results") || strings.Contains(text, "live") {
		t.Errorf("no-live run should not print live heading:\n%s", text)
	}

	out.Reset()
	errBuf.Reset()
	if code := runMain([]string{"--color", "--no-color"}, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), "mutually exclusive") {
		t.Fatalf("color conflict code=%d stderr=%q", code, errBuf.String())
	}
	if code := runMain([]string{"--unknown-flag"}, &out, &errBuf); code != 2 {
		t.Fatalf("unknown flag code=%d", code)
	}
}

func TestRunMainColorAndCoverageModes(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/colorfixture\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "lib.go"), []byte("package cf\nfunc X() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "x_test.go"), []byte("package cf\nimport \"testing\"\nfunc TestX(t *testing.T) { if X() != 1 { t.Fatal(\"bad\") } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	var out, errBuf bytes.Buffer
	if code := runMain([]string{"--short", "--color", "--no-cover", "--summary", "--package", "."}, &out, &errBuf); code != 0 {
		t.Fatalf("color run = %d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "\x1b[") {
		t.Fatalf("color run produced no ANSI escapes: %q", out.String())
	}
}

var ansiEscapeRe = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func stripANSI(s string) string { return ansiEscapeRe.ReplaceAllString(s, "") }

func TestTablesAlignWithColors(t *testing.T) {
	p := palette{enabled: true}
	tests := map[testKey]*testInfo{
		{"pkg", "TestOne"}: {Package: "pkg", Name: "TestOne", File: "one_test.go", Line: 1, Status: "pass", Elapsed: 0.1},
		{"pkg", "TestTwo"}: {Package: "pkg", Name: "TestTwo", File: "very_long_test_file_name_that_still_fits_test.go", Line: 2, Status: "skip", Elapsed: 61},
	}
	var buf bytes.Buffer
	printFileSummaries(&buf, aggregateByFile(tests), p)
	lines := strings.Split(strings.TrimSpace(stripANSI(buf.String())), "\n")
	header := lines[1]
	for _, line := range lines[3:] {
		if len([]rune(line)) != len([]rune(header)) {
			t.Fatalf("file summary row misaligned:\n%q\n%q", header, line)
		}
	}

	buf.Reset()
	printCoverage(&buf, map[string][2]int{
		"a.go":                       {8, 10},
		"cmd/very/long/path/file.go": {0, 5},
	}, p)
	lines = strings.Split(strings.TrimSpace(stripANSI(buf.String())), "\n")
	header = lines[1]
	for _, line := range lines[3:] {
		if len([]rune(line)) != len([]rune(header)) {
			t.Fatalf("coverage row misaligned:\n%q\n%q", header, line)
		}
	}
	if !strings.Contains(buf.String(), "\x1b[") {
		t.Fatal("colored table output should include ANSI codes")
	}
}

func TestFilterCoverageForTestedPackages(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	noTestDir := filepath.Join(dir, "examples", "noop")
	testedDir := filepath.Join(dir, "pkg")
	coverage := map[string][2]int{
		"examples/noop/main.go": {0, 10},
		"pkg/lib.go":            {5, 10},
	}
	packages := []packageInfo{
		{Dir: noTestDir, ImportPath: "example.com/x/examples/noop"},
		{Dir: testedDir, ImportPath: "example.com/x/pkg", TestGoFiles: []string{"lib_test.go"}},
	}
	filtered := filterCoverageForTestedPackages(coverage, packages)
	if len(filtered) != 1 || filtered["pkg/lib.go"] != [2]int{5, 10} {
		t.Fatalf("filtered coverage = %v", filtered)
	}
	if got := filterCoverageForTestedPackages(nil, packages); len(got) != 0 {
		t.Fatalf("nil coverage filter = %v", got)
	}
	// Root package without tests excludes everything; unrelated outside dirs are left alone.
	rootNoTests := []packageInfo{{Dir: dir}}
	if got := filterCoverageForTestedPackages(coverage, rootNoTests); len(got) != 0 {
		t.Fatalf("root no-test filter = %v", got)
	}
	outside := []packageInfo{{Dir: "/definitely/outside/root"}}
	if got := filterCoverageForTestedPackages(coverage, outside); len(got) != 2 {
		t.Fatalf("outside package filter = %v", got)
	}
	if paintCoveragePctWidth(75, 7, palette{enabled: false}) != "  75.0%" {
		t.Fatalf("paintCoveragePctWidth = %q", paintCoveragePctWidth(75, 7, palette{enabled: false}))
	}
}
