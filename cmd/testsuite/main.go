// Command testsuite is a Go-native colored test runner for this repository.
//
// It wraps `go test -json`, maps every top-level test and subtest to its
// defining *_test.go file and line, prints colored statuses and timings per
// file, shows failure output, and summarizes statement coverage per source
// file. It replaces the earlier Python helper so running the suite only
// requires the Go toolchain.
//
// Usage:
//
//	go run ./cmd/testsuite                 # all tests + coverage, live per-test status
//	go run ./cmd/testsuite --race          # race detector + atomic coverage
//	go run ./cmd/testsuite --short         # skip live browser tests
//	go run ./cmd/testsuite --summary       # final per-file table + failures
//	go run ./cmd/testsuite --no-live       # buffer results until tests finish
//	go run ./cmd/testsuite --no-color      # plain output (also respects NO_COLOR)
//	go run ./cmd/testsuite --package .     # limit to a package pattern
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	ansiReset   = "\x1b[0m"
	ansiBold    = "\x1b[1m"
	ansiDim     = "\x1b[2m"
	ansiRed     = "\x1b[1;31m"
	ansiGreen   = "\x1b[1;32m"
	ansiYellow  = "\x1b[1;33m"
	ansiBlue    = "\x1b[1;34m"
	ansiCyan    = "\x1b[1;36m"
	ansiGray    = "\x1b[2;90m"
	unknownFile = "(unknown file)"
)

type palette struct {
	enabled bool
}

func (p palette) style(text string, codes ...string) string {
	if !p.enabled || len(codes) == 0 {
		return text
	}
	return strings.Join(codes, "") + text + ansiReset
}

func (p palette) badge(status string) string {
	label := "RUN "
	var code string
	switch status {
	case "pass":
		label, code = "PASS", ansiGreen
	case "fail":
		label, code = "FAIL", ansiRed
	case "skip":
		label, code = "SKIP", ansiYellow
	default:
		code = ansiGray
	}
	return p.style("["+label+"]", code)
}

func paintCoveragePct(pct float64, p palette) string {
	return paintCoveragePctWidth(pct, 6, p)
}

func paintCoveragePctWidth(pct float64, width int, p palette) string {
	text := padLeft(fmt.Sprintf("%.1f%%", pct), width)
	switch {
	case pct >= 80:
		return p.style(text, ansiGreen)
	case pct >= 60:
		return p.style(text, ansiYellow)
	default:
		return p.style(text, ansiRed)
	}
}

func coverageBar(pct float64, width int) string {
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	filled := int(float64(width)*pct/100 + 0.5)
	return strings.Repeat("#", filled) + strings.Repeat("-", width-filled)
}

func formatSeconds(seconds float64) string {
	if seconds >= 60 {
		return fmt.Sprintf("%.1fm", seconds/60)
	}
	return fmt.Sprintf("%.2fs", seconds)
}

func padRight(s string, width int) string {
	n := utf8.RuneCountInString(s)
	if n >= width {
		return s
	}
	return s + strings.Repeat(" ", width-n)
}

func padLeft(s string, width int) string {
	n := utf8.RuneCountInString(s)
	if n >= width {
		return s
	}
	return strings.Repeat(" ", width-n) + s
}

type packageInfo struct {
	Dir          string   `json:"Dir"`
	ImportPath   string   `json:"ImportPath"`
	TestGoFiles  []string `json:"TestGoFiles"`
	XTestGoFiles []string `json:"XTestGoFiles"`
}

type sourceLocation struct {
	File string
	Line int
}

type testInfo struct {
	Package string
	Name    string
	File    string
	Line    int
	Parent  string
	Status  string
	Elapsed float64
	Output  []string
}

func (t *testInfo) key() testKey { return testKey{t.Package, t.Name} }
func (t *testInfo) topName() string {
	if i := strings.IndexByte(t.Name, '/'); i >= 0 {
		return t.Name[:i]
	}
	return t.Name
}
func (t *testInfo) depth() int { return strings.Count(t.Name, "/") }

type testKey struct {
	Package string
	Name    string
}

type fileSummary struct {
	File     string
	TopLevel int
	Subtests int
	Passed   int
	Failed   int
	Skipped  int
	Elapsed  float64
}

func (s fileSummary) status() string {
	if s.Failed > 0 {
		return "fail"
	}
	if s.Passed == 0 && s.Skipped > 0 {
		return "skip"
	}
	return "pass"
}

type rawEvent struct {
	Action  string  `json:"Action"`
	Package string  `json:"Package"`
	Test    string  `json:"Test"`
	Output  string  `json:"Output"`
	Elapsed float64 `json:"Elapsed"`
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(value string) error {
	*s = append(*s, value)
	return nil
}

type options struct {
	race     bool
	short    bool
	failFast bool
	noCover  bool
	summary  bool
	noLive   bool
	force    bool
	noColor  bool
	packages stringList
}

func main() {
	os.Exit(runMain(os.Args[1:], os.Stdout, os.Stderr))
}

func runMain(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("testsuite", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts options
	fs.BoolVar(&opts.race, "race", false, "run with Go race detector")
	fs.BoolVar(&opts.short, "short", false, "pass -short to skip live browser tests")
	fs.BoolVar(&opts.failFast, "fail-fast", false, "stop after the first failing test")
	fs.BoolVar(&opts.noCover, "no-cover", false, "disable coverage profile collection")
	fs.BoolVar(&opts.summary, "summary", false, "show per-file summary and failures only")
	fs.BoolVar(&opts.noLive, "no-live", false, "disable live per-test output while tests are running")
	fs.BoolVar(&opts.force, "color", false, "force ANSI colors")
	fs.BoolVar(&opts.noColor, "no-color", false, "disable ANSI colors")
	fs.Var(&opts.packages, "package", "limit to a package pattern (repeatable)")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "GoAndBypassCloudflare Go-native test suite")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if opts.force && opts.noColor {
		fmt.Fprintln(stderr, "--color and --no-color are mutually exclusive")
		return 2
	}
	colorEnabled := opts.force
	if !colorEnabled && !opts.noColor {
		colorEnabled = stdoutIsTerminal() && os.Getenv("NO_COLOR") == ""
	}
	p := palette{enabled: colorEnabled}

	packages, err := listPackages()
	if err != nil {
		fmt.Fprintf(stderr, "go list failed: %v\n", err)
		return 1
	}
	locations := discoverTests(packages)
	modulePath := modulePath()

	printHeader(stdout, p, opts)

	targets := []string(opts.packages)
	if len(targets) == 0 {
		targets = []string{"./..."}
	}
	cmdArgs := []string{"test", "-json", "-count=1"}
	if opts.race {
		cmdArgs = append(cmdArgs, "-race")
	}
	if opts.short {
		cmdArgs = append(cmdArgs, "-short")
	}
	if opts.failFast {
		cmdArgs = append(cmdArgs, "-failfast")
	}
	coverFile := ""
	if !opts.noCover {
		f, err := os.CreateTemp("", "gabcf-cover-*.out")
		if err != nil {
			fmt.Fprintf(stderr, "create coverage profile: %v\n", err)
			return 1
		}
		coverFile = f.Name()
		_ = f.Close()
		defer os.Remove(coverFile)
		cmdArgs = append(cmdArgs, "-coverprofile="+coverFile)
		if opts.race {
			cmdArgs = append(cmdArgs, "-covermode=atomic")
		}
	}
	cmdArgs = append(cmdArgs, targets...)

	started := time.Now()
	cmd := exec.Command("go", cmdArgs...)
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		fmt.Fprintf(stderr, "go test stdout pipe failed: %v\n", err)
		return 1
	}
	// Build errors are written to stderr; send them through the same JSON/line stream.
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(stderr, "go test failed to run: %v\n", err)
		return 1
	}

	live := !opts.noLive
	tests, packageOutput, failedPackages, buildOutput := parseTestEventsWithCallback(stdoutPipe, locations, func(info *testInfo, action string) {
		if live {
			printLiveEvent(stdout, info, action, p)
		}
	})
	runErr := cmd.Wait()
	wall := time.Since(started)
	if live {
		fmt.Fprintln(stdout)
	}
	returnCode := 0
	if runErr != nil {
		if exitErr, ok := runErr.(*exec.ExitError); ok {
			returnCode = exitErr.ExitCode()
		} else {
			fmt.Fprintf(stderr, "go test failed to run: %v\n", runErr)
			return 1
		}
	}

	summaries := aggregateByFile(tests)
	printFileSummaries(stdout, summaries, p)
	if !opts.summary {
		printTestDetails(stdout, tests, p)
	}
	if !opts.noCover && coverFile != "" {
		if coverage, err := parseCoverage(coverFile, modulePath); err == nil && len(coverage) > 0 {
			coverage = filterCoverageForTestedPackages(coverage, packages)
			if len(coverage) > 0 {
				printCoverage(stdout, coverage, p)
			}
		}
	}
	printFailures(stdout, tests, failedPackages, packageOutput, buildOutput, p)

	total, passed, failed, skipped := 0, 0, 0, 0
	for _, t := range tests {
		total++
		switch t.Status {
		case "pass":
			passed++
		case "fail":
			failed++
		case "skip":
			skipped++
		}
	}
	fmt.Fprintln(stdout, p.style("Summary", ansiBlue))
	passedText := p.style(strconv.Itoa(passed), ansiGreen)
	failedText := "0"
	if failed > 0 {
		failedText = p.style(strconv.Itoa(failed), ansiRed)
	}
	skippedText := "0"
	if skipped > 0 {
		skippedText = p.style(strconv.Itoa(skipped), ansiYellow)
	}
	fmt.Fprintf(stdout, "  %s tests: %s passed, %s failed, %s skipped in %s\n",
		p.style(strconv.Itoa(total), ansiBold),
		passedText, failedText, skippedText, formatSeconds(wall.Seconds()))
	allPassed := returnCode == 0 && failed == 0 && len(failedPackages) == 0 && len(buildOutput) == 0
	if allPassed {
		fmt.Fprintln(stdout, "  "+p.style("Result: ALL TESTS PASSED", ansiGreen))
		return 0
	}
	fmt.Fprintln(stdout, "  "+p.style("Result: FAILURES DETECTED", ansiRed))
	if returnCode != 0 {
		return returnCode
	}
	return 1
}

func stdoutIsTerminal() bool {
	info, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

func runGo(args ...string) ([]byte, error) {
	cmd := exec.Command("go", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	data, err := cmd.Output()
	if err != nil {
		if s := strings.TrimSpace(stderr.String()); s != "" {
			return nil, fmt.Errorf("%v: %s", err, s)
		}
		return nil, err
	}
	return data, nil
}

func listPackages() ([]packageInfo, error) {
	data, err := runGo("list", "-json", "./...")
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	var out []packageInfo
	for {
		var pkg packageInfo
		if err := dec.Decode(&pkg); err != nil {
			if err == io.EOF {
				break
			}
			return nil, err
		}
		out = append(out, pkg)
	}
	return out, nil
}

func modulePath() string {
	data, err := runGo("list", "-m")
	if err != nil {
		return ""
	}
	path := strings.TrimSpace(string(data))
	if path == "command-line-arguments" {
		return ""
	}
	return path
}

func discoverTests(packages []packageInfo) map[testKey]sourceLocation {
	locations := map[testKey]sourceLocation{}
	for _, pkg := range packages {
		files := append(append([]string(nil), pkg.TestGoFiles...), pkg.XTestGoFiles...)
		for _, filename := range files {
			path := filepath.Join(pkg.Dir, filename)
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				continue
			}
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Recv != nil || fn.Name == nil {
					continue
				}
				name := fn.Name.Name
				if !isTestName(name) {
					continue
				}
				key := testKey{pkg.ImportPath, name}
				if _, exists := locations[key]; exists {
					continue
				}
				locations[key] = sourceLocation{File: filename, Line: fset.Position(fn.Pos()).Line}
			}
		}
	}
	return locations
}

func isTestName(name string) bool {
	for _, prefix := range []string{"Test", "Fuzz", "Example"} {
		if strings.HasPrefix(name, prefix) && len(name) > len(prefix) {
			return true
		}
	}
	return false
}

type testEventCallback func(info *testInfo, action string)

func parseTestEvents(raw io.Reader, locations map[testKey]sourceLocation) (
	map[testKey]*testInfo,
	map[string][]string,
	map[string]bool,
	[]string,
) {
	return parseTestEventsWithCallback(raw, locations, nil)
}

func parseTestEventsWithCallback(raw io.Reader, locations map[testKey]sourceLocation, onEvent testEventCallback) (
	map[testKey]*testInfo,
	map[string][]string,
	map[string]bool,
	[]string,
) {
	tests := map[testKey]*testInfo{}
	packageOutput := map[string][]string{}
	failedPackages := map[string]bool{}
	var buildOutput []string

	scanner := bufio.NewScanner(raw)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev rawEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			buildOutput = append(buildOutput, line)
			continue
		}
		switch ev.Action {
		case "output":
			if ev.Test != "" {
				info := ensureTest(tests, ev.Package, ev.Test)
				info.Output = append(info.Output, ev.Output)
				if strings.Contains(ev.Test, "/") {
					parentName := ev.Test[:strings.LastIndexByte(ev.Test, '/')]
					parent := ensureTest(tests, ev.Package, parentName)
					parent.Output = append(parent.Output, ev.Output)
				}
			} else {
				packageOutput[ev.Package] = append(packageOutput[ev.Package], ev.Output)
				lower := strings.ToLower(ev.Output)
				if strings.Contains(lower, "build failed") || strings.Contains(lower, "cannot find package") || strings.Contains(ev.Output, "# ") {
					buildOutput = append(buildOutput, strings.TrimRight(ev.Output, "\r\n"))
				}
			}
		case "run", "pass", "fail", "skip":
			if ev.Test == "" {
				if ev.Action == "fail" {
					failedPackages[ev.Package] = true
				}
				if onEvent != nil && (ev.Action == "fail" || ev.Action == "skip") {
					onEvent(&testInfo{Package: ev.Package, Name: ev.Package, File: "(package)", Status: ev.Action, Elapsed: ev.Elapsed}, ev.Action)
				}
				continue
			}
			info := ensureTest(tests, ev.Package, ev.Test)
			info.Status = ev.Action
			if ev.Action == "run" {
				info.Elapsed = 0
			} else {
				info.Elapsed = ev.Elapsed
			}
			if onEvent != nil {
				snapshot := *info
				setTestLocation(&snapshot, locations)
				onEvent(&snapshot, ev.Action)
			}
		}
	}

	for _, info := range tests {
		if _, ok := tests[testKey{info.Package, info.topName()}]; !ok {
			tests[testKey{info.Package, info.topName()}] = &testInfo{Package: info.Package, Name: info.topName()}
		}
	}
	for _, info := range tests {
		setTestLocation(info, locations)
	}
	return tests, packageOutput, failedPackages, buildOutput
}

func setTestLocation(info *testInfo, locations map[testKey]sourceLocation) {
	if info == nil {
		return
	}
	top := info.topName()
	if strings.Contains(info.Name, "/") {
		info.Parent = info.Name[:strings.LastIndexByte(info.Name, '/')]
	}
	loc := locations[testKey{info.Package, top}]
	if loc.File == "" {
		loc.File = unknownFile
	}
	info.File = loc.File
	info.Line = loc.Line
}

func ensureTest(tests map[testKey]*testInfo, pkg, name string) *testInfo {
	key := testKey{pkg, name}
	info, ok := tests[key]
	if !ok {
		info = &testInfo{Package: pkg, Name: name}
		tests[key] = info
	}
	return info
}

func aggregateByFile(tests map[testKey]*testInfo) map[string]*fileSummary {
	summaries := map[string]*fileSummary{}
	for _, info := range tests {
		file := info.File
		if file == "" {
			file = unknownFile
		}
		summary, ok := summaries[file]
		if !ok {
			summary = &fileSummary{File: file}
			summaries[file] = summary
		}
		if info.depth() == 0 {
			summary.TopLevel++
			summary.Elapsed += info.Elapsed
		} else {
			summary.Subtests++
		}
		switch info.Status {
		case "pass":
			summary.Passed++
		case "fail":
			summary.Failed++
		case "skip":
			summary.Skipped++
		}
	}
	return summaries
}

func parseCoverage(profilePath, modulePath string) (map[string][2]int, error) {
	data, err := os.ReadFile(profilePath)
	if err != nil {
		return nil, err
	}
	totals := map[string]int{}
	covered := map[string]int{}
	prefix := strings.TrimRight(modulePath, "/") + "/"
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "mode:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		colon := strings.LastIndexByte(fields[0], ':')
		if colon <= 0 {
			continue
		}
		filePath := fields[0][:colon]
		statements, err1 := strconv.Atoi(fields[1])
		count, err2 := strconv.Atoi(fields[2])
		if err1 != nil || err2 != nil {
			continue
		}
		rel := filePath
		if modulePath != "" && strings.HasPrefix(filePath, prefix) {
			rel = strings.TrimPrefix(filePath, prefix)
		}
		totals[rel] += statements
		if count > 0 {
			covered[rel] += statements
		}
	}
	out := make(map[string][2]int, len(totals))
	for file, total := range totals {
		out[file] = [2]int{covered[file], total}
	}
	return out, nil
}

// filterCoverageForTestedPackages removes files from packages that contain no
// test files. Coverage profiles include untested packages at 0%, which are not
// failures and should not drag down the reported overall coverage.
func filterCoverageForTestedPackages(coverage map[string][2]int, packages []packageInfo) map[string][2]int {
	if len(coverage) == 0 {
		return coverage
	}
	wd, err := os.Getwd()
	if err != nil {
		return coverage
	}
	var prefixes []string
	for _, pkg := range packages {
		if len(pkg.TestGoFiles) > 0 || len(pkg.XTestGoFiles) > 0 {
			continue
		}
		if pkg.Dir == "" {
			continue
		}
		rel, err := filepath.Rel(wd, pkg.Dir)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			prefixes = append(prefixes, "")
		} else {
			prefixes = append(prefixes, rel+"/")
		}
	}
	if len(prefixes) == 0 {
		return coverage
	}
	filtered := make(map[string][2]int, len(coverage))
	for file, counts := range coverage {
		skip := false
		for _, prefix := range prefixes {
			if prefix == "" || strings.HasPrefix(file, prefix) {
				skip = true
				break
			}
		}
		if !skip {
			filtered[file] = counts
		}
	}
	return filtered
}

func printHeader(w io.Writer, p palette, opts options) {
	fmt.Fprintln(w, p.style("GoAndBypassCloudflare Test Suite", ansiCyan))
	parts := []string{"go test -count=1 ./..."}
	if opts.race {
		parts = append(parts, "race")
	}
	if opts.short {
		parts = append(parts, "short")
	}
	if opts.failFast {
		parts = append(parts, "failfast")
	}
	if opts.noCover {
		parts = append(parts, "no coverage")
	}
	fmt.Fprintln(w, "  "+p.style(strings.Join(parts, " | "), ansiGray))
	fmt.Fprintln(w)
}

// printLiveEvent streams a colored line whenever a test starts or finishes.
// Top-level lines include the test file and source line; subtests are indented
// beneath their parent and only print final results to keep output readable.
func printLiveEvent(w io.Writer, info *testInfo, action string, p palette) {
	if info == nil {
		return
	}
	if action == "run" && info.depth() > 0 {
		return
	}
	if info.File == "(package)" {
		fmt.Fprintf(w, "  %s %s\n", p.badge(action), info.Name)
		return
	}
	file := info.File
	if file == "" {
		file = unknownFile
	}
	location := file
	if info.Line > 0 {
		location = fmt.Sprintf("%s:%d", file, info.Line)
	}
	if info.depth() == 0 {
		if action == "run" {
			fmt.Fprintf(w, "  %s %s  %s\n", p.badge(action), p.style(location, ansiCyan), info.Name)
			return
		}
		fmt.Fprintf(w, "  %s %s  %s %s\n", p.badge(action), p.style(location, ansiCyan),
			info.Name, p.style(formatSeconds(info.Elapsed), ansiGray))
		return
	}
	indent := "  " + strings.Repeat("  ", info.depth()) + "└─ "
	fmt.Fprintf(w, "%s%s %s %s\n", indent, p.badge(action), info.Name,
		p.style(formatSeconds(info.Elapsed), ansiGray))
}

func printFileSummaries(w io.Writer, summaries map[string]*fileSummary, p palette) {
	fmt.Fprintln(w, p.style("Tests by file", ansiBlue))
	list := make([]*fileSummary, 0, len(summaries))
	fileWidth := 38
	for _, s := range summaries {
		list = append(list, s)
		if n := utf8.RuneCountInString(s.File); n > fileWidth {
			fileWidth = n
		}
	}
	sort.Slice(list, func(i, j int) bool {
		if (list[i].File == unknownFile) != (list[j].File == unknownFile) {
			return list[j].File == unknownFile
		}
		return list[i].File < list[j].File
	})
	header := fmt.Sprintf("  %-*s %4s %4s %5s %5s %5s %9s  %s", fileWidth, "Test file", "Top", "Sub", "Pass", "Fail", "Skip", "Time", "Status")
	fmt.Fprintln(w, p.style(header, ansiBold))
	fmt.Fprintln(w, p.style("  "+strings.Repeat("-", len(header)-2), ansiGray))
	for _, s := range list {
		status := p.badge(s.status())
		fileName := p.style(padRight(s.File, fileWidth), ansiCyan)
		passed := p.style(fmt.Sprintf("%5d", s.Passed), ansiGreen)
		failedText := fmt.Sprintf("%5d", s.Failed)
		if s.Failed > 0 {
			failedText = p.style(failedText, ansiRed)
		}
		skipped := fmt.Sprintf("%5d", s.Skipped)
		if s.Skipped > 0 {
			skipped = p.style(skipped, ansiYellow)
		}
		fmt.Fprintf(w, "  %s %4d %4d %s %s %s %9s  %s\n",
			fileName, s.TopLevel, s.Subtests, passed, failedText, skipped,
			formatSeconds(s.Elapsed), status)
	}
	fmt.Fprintln(w)
}

func printTestDetails(w io.Writer, tests map[testKey]*testInfo, p palette) {
	fmt.Fprintln(w, p.style("Test results", ansiBlue))
	grouped := map[string][]*testInfo{}
	for _, info := range tests {
		file := info.File
		if file == "" {
			file = unknownFile
		}
		grouped[file] = append(grouped[file], info)
	}
	files := make([]string, 0, len(grouped))
	for file := range grouped {
		files = append(files, file)
	}
	sort.Slice(files, func(i, j int) bool {
		if (files[i] == unknownFile) != (files[j] == unknownFile) {
			return files[j] == unknownFile
		}
		return files[i] < files[j]
	})
	for _, file := range files {
		entries := grouped[file]
		failed, skipped := 0, 0
		for _, e := range entries {
			if e.Status == "fail" {
				failed++
			}
			if e.Status == "skip" {
				skipped++
			}
		}
		fileStatus := "pass"
		if failed > 0 {
			fileStatus = "fail"
		} else if len(entries) > 0 && skipped == len(entries) {
			fileStatus = "skip"
		}
		fmt.Fprintf(w, "  %s  %s\n", p.style(file, ansiCyan), p.badge(fileStatus))
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].Line != entries[j].Line {
				return entries[i].Line < entries[j].Line
			}
			return entries[i].Name < entries[j].Name
		})
		for _, info := range entries {
			indent := "    " + strings.Repeat("  ", info.depth())
			prefix := ""
			if info.depth() > 0 {
				prefix = "└─ "
			}
			location := info.File
			if info.Line > 0 {
				location = fmt.Sprintf("%s:%d", info.File, info.Line)
			}
			status := info.Status
			if status == "" {
				status = "run"
			}
			elapsed := ""
			if status == "pass" || status == "fail" || status == "skip" {
				elapsed = formatSeconds(info.Elapsed)
			}
			fmt.Fprintf(w, "%s%s%s %s %s %s\n", indent, prefix, p.badge(status), info.Name,
				p.style("("+location+")", ansiGray), p.style(elapsed, ansiGray))
		}
	}
	fmt.Fprintln(w)
}

func printCoverage(w io.Writer, coverage map[string][2]int, p palette) {
	totalCovered, totalStatements := 0, 0
	for _, c := range coverage {
		totalCovered += c[0]
		totalStatements += c[1]
	}
	if totalStatements == 0 {
		fmt.Fprintln(w, p.style("Coverage: no coverable statements", ansiYellow))
		return
	}
	totalPct := 100 * float64(totalCovered) / float64(totalStatements)
	type covItem struct {
		file string
		cov  [2]int
		pct  float64
	}
	items := make([]covItem, 0, len(coverage))
	fileWidth := 40
	for file, c := range coverage {
		pct := 100.0
		if c[1] > 0 {
			pct = 100 * float64(c[0]) / float64(c[1])
		}
		items = append(items, covItem{file, c, pct})
		if n := utf8.RuneCountInString(file); n > fileWidth {
			fileWidth = n
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].pct != items[j].pct {
			return items[i].pct < items[j].pct
		}
		return items[i].file < items[j].file
	})
	fmt.Fprintf(w, "%s  (overall %s  %d/%d statements)\n",
		p.style("Coverage by source file", ansiBlue), paintCoveragePct(totalPct, p), totalCovered, totalStatements)
	header := fmt.Sprintf("  %-*s %-18s %7s %12s  %s", fileWidth, "Source file", "Cover", "Percent", "Statements", "Status")
	fmt.Fprintln(w, p.style(header, ansiBold))
	fmt.Fprintln(w, p.style("  "+strings.Repeat("-", len(header)-2), ansiGray))
	for _, item := range items {
		status := "fail"
		barCode := ansiRed
		if item.pct >= 80 {
			status, barCode = "pass", ansiGreen
		} else if item.pct >= 60 {
			status, barCode = "skip", ansiYellow
		}
		bar := p.style(coverageBar(item.pct, 18), barCode)
		if !p.enabled {
			bar = coverageBar(item.pct, 18)
		}
		fileName := p.style(padRight(item.file, fileWidth), ansiCyan)
		statements := padLeft(fmt.Sprintf("%d/%d", item.cov[0], item.cov[1]), 12)
		fmt.Fprintf(w, "  %s %s %s %s  %s\n",
			fileName, bar, paintCoveragePctWidth(item.pct, 7, p),
			statements, p.badge(status))
	}
	fmt.Fprintln(w)
}

func printFailures(
	w io.Writer,
	tests map[testKey]*testInfo,
	failedPackages map[string]bool,
	packageOutput map[string][]string,
	buildOutput []string,
	p palette,
) {
	var failures []*testInfo
	for _, info := range tests {
		if info.Status == "fail" {
			failures = append(failures, info)
		}
	}
	if len(failures) == 0 && len(failedPackages) == 0 && len(buildOutput) == 0 {
		return
	}
	fmt.Fprintln(w, p.style("Failure details", ansiRed))
	if len(buildOutput) > 0 {
		fmt.Fprintln(w, "  "+p.style("Build / setup output:", ansiRed))
		for _, line := range buildOutput {
			fmt.Fprintln(w, p.style("    "+line, ansiRed))
		}
	}
	sort.Slice(failures, func(i, j int) bool {
		if failures[i].File != failures[j].File {
			return failures[i].File < failures[j].File
		}
		if failures[i].Line != failures[j].Line {
			return failures[i].Line < failures[j].Line
		}
		return failures[i].Name < failures[j].Name
	})
	failedKeys := map[testKey]bool{}
	for _, info := range failures {
		failedKeys[info.key()] = true
	}
	for _, info := range failures {
		if info.Parent != "" && failedKeys[testKey{info.Package, info.Parent}] {
			continue
		}
		fmt.Fprintln(w, "  "+p.style(fmt.Sprintf("%s:%d %s", info.File, info.Line, info.Name), ansiRed, ansiBold))
		for _, line := range info.Output {
			stripped := strings.TrimRight(line, "\r\n")
			trimmed := strings.TrimSpace(stripped)
			if trimmed == "" {
				continue
			}
			if trimmed == "=== RUN   "+info.Name || trimmed == "--- FAIL: "+info.Name {
				continue
			}
			fmt.Fprintln(w, p.style("    "+stripped, ansiRed))
		}
	}
	for pkg := range failedPackages {
		hasTestFailure := false
		for _, info := range failures {
			if info.Package == pkg {
				hasTestFailure = true
				break
			}
		}
		if hasTestFailure {
			continue
		}
		fmt.Fprintln(w, "  "+p.style("Package failed: "+pkg, ansiRed, ansiBold))
		for _, line := range packageOutput[pkg] {
			stripped := strings.TrimSpace(line)
			if stripped != "" {
				fmt.Fprintln(w, p.style("    "+stripped, ansiRed))
			}
		}
	}
	fmt.Fprintln(w)
}
