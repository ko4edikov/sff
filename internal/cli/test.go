package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/illiakochedykov/sff/pkg/auth"
	"github.com/illiakochedykov/sff/pkg/gitchange"
	"github.com/illiakochedykov/sff/pkg/progress"
	"github.com/illiakochedykov/sff/pkg/sfapi"
)

func newTestCmd() *cobra.Command {
	var classNames []string
	var commit string
	var testLevel, apiVersion string
	var coverage, detailed, concise, asJSON, dryRun, changed, async bool
	var wait int
	cmd := &cobra.Command{
		Use:   "test",
		Short: "Run Apex tests in an org and report results and code coverage",
		Long: "Run Apex tests asynchronously via the Tooling API (like sf apex run test) and\n" +
			"print per-method results. Select tests with -n Class or -n Class.method\n" +
			"(class names may contain * wildcards, e.g. -n 'Account*Test')\n" +
			"(repeatable, comma-separated allowed), or with -l RunLocalTests|RunAllTestsInOrg.\n" +
			"Add -c/--code-coverage to list line coverage of every class and trigger the\n" +
			"tests exercised (with uncovered lines), plus the org-wide percentage;\n" +
			"--detailed-coverage adds per-test-method coverage per class, --concise limits the\n" +
			"final report to failures and the summary. Exits 1 if any test fails.\n" +
			"With --async the run is only queued: the Test Run Id is printed and sff exits;\n" +
			"fetch the results later with `sff test report <id>` (or pick from `sff test report`).\n" +
			"--async -w N instead waits up to N minutes here and prints the report; if that\n" +
			"time runs out the Id is printed so you can fetch the results later.\n\n" +
			"Use --changed to run the test classes (@IsTest) added or modified in the git\n" +
			"working tree vs HEAD (staged, unstaged, untracked), like sff deploy --changed, or\n" +
			"--commit <sha> for the test classes one commit added or modified.",
		Example: `  sff test -n MyTest
  sff test -n MyTest.testInsert -n OtherTest -c
  sff test -n 'Account*Test' -c
  sff test -n 'Account*Test' --dry-run
  sff test --changed -c
  sff test --commit HEAD~1 -c
  sff test -l RunLocalTests --code-coverage
  sff test -n MyTest -c --detailed-coverage
  sff test -n MyTest --concise
  sff test -n MyTest -c --json
  sff test -l RunLocalTests --async        # queue, print the Id, return at once
  sff test -l RunLocalTests --async -w 30  # wait up to 30 min, then print the Id`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			var req sfapi.ApexTestRequest
			var err error
			if changed || commit != "" {
				req, err = changedTestRequest("", commit)
			} else {
				req, err = buildTestRequest(classNames, testLevel)
			}
			if err != nil {
				return err
			}
			if detailed && !coverage {
				return fmt.Errorf("--detailed-coverage requires -c/--code-coverage")
			}
			if wait < 0 {
				return fmt.Errorf("--wait must be zero or positive (minutes)")
			}
			// --async alone queues and exits; with -w it waits up to that long (like sf).
			if async && wait == 0 && (coverage || concise) {
				return fmt.Errorf("--async without -w only queues the run; -c and --concise apply to `sff test report <id>` (or add -w to wait here)")
			}
			async = async && wait == 0
			return runTests(cmd.Context(), req, apiVersion, testReport{Coverage: coverage, Detailed: detailed, Concise: concise}, asJSON, dryRun, async, time.Duration(wait)*time.Minute)
		},
	}
	cmd.Flags().StringArrayVarP(&classNames, "class-names", "n", nil, "test class, or Class.method (repeatable, comma-separated allowed)")
	cmd.Flags().StringVarP(&testLevel, "test-level", "l", "", "RunLocalTests|RunAllTestsInOrg")
	cmd.Flags().BoolVarP(&coverage, "code-coverage", "c", false, "report code coverage of the classes the tests exercised")
	cmd.Flags().BoolVar(&detailed, "detailed-coverage", false, "with -c: also show, per test method, the coverage it achieved on each class (like sf)")
	cmd.Flags().BoolVar(&concise, "concise", false, "print only failing tests (and the summary) in the final report")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the result as JSON")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "resolve the tests to run (expanding * wildcards) and print them without running")
	cmd.Flags().BoolVar(&changed, "changed", false, "run the test classes changed in the git working tree vs HEAD (staged, unstaged, untracked)")
	cmd.Flags().BoolVar(&async, "async", false, "queue the run, print its Test Run Id and exit without waiting (see `sff test report <id>`); with -w, wait up to that many minutes instead")
	cmd.Flags().IntVarP(&wait, "wait", "w", 0, "minutes to wait for the run to finish (0 = wait indefinitely)")
	cmd.Flags().StringVar(&apiVersion, "api-version", "", apiVersionUsage)
	cmd.Flags().StringVar(&commit, "commit", "", "run the test classes (@IsTest) a git commit added or modified (vs its first parent)")
	cmd.AddCommand(newTestReportCmd())
	cmd.AddCommand(newTestListCmd())
	cmd.MarkFlagsMutuallyExclusive("class-names", "test-level", "changed", "commit")
	addTargetOrgFlag(cmd)
	return cmd
}

// buildTestRequest turns the -n/-l flags into a runner request. Class.method
// entries for the same class are merged; a bare Class entry runs the whole class.
func buildTestRequest(classNames []string, level string) (sfapi.ApexTestRequest, error) {
	if level != "" {
		switch strings.ToLower(strings.TrimSpace(level)) {
		case "runlocaltests":
			return sfapi.ApexTestRequest{TestLevel: "RunLocalTests"}, nil
		case "runalltestsinorg":
			return sfapi.ApexTestRequest{TestLevel: "RunAllTestsInOrg"}, nil
		}
		return sfapi.ApexTestRequest{}, fmt.Errorf("invalid --test-level %q (want RunLocalTests or RunAllTestsInOrg)", level)
	}
	var items []sfapi.ApexTestItem
	idx := map[string]int{}
	whole := map[string]bool{}
	for _, raw := range classNames {
		for _, spec := range strings.Split(raw, ",") {
			spec = strings.TrimSpace(spec)
			if spec == "" {
				continue
			}
			class, method, _ := strings.Cut(spec, ".")
			i, ok := idx[class]
			if !ok {
				i = len(items)
				idx[class] = i
				items = append(items, sfapi.ApexTestItem{ClassName: class})
			}
			if method == "" {
				whole[class] = true
			} else {
				items[i].TestMethods = append(items[i].TestMethods, method)
			}
		}
	}
	if len(items) == 0 {
		return sfapi.ApexTestRequest{}, fmt.Errorf("specify tests with -n Class[.method] or -l RunLocalTests")
	}
	for i := range items {
		if whole[items[i].ClassName] {
			items[i].TestMethods = nil
		}
	}
	return sfapi.ApexTestRequest{Tests: items}, nil
}

var isTestRe = regexp.MustCompile(`(?i)@istest\b`)

// changedTestRequest builds a runner request from the @IsTest Apex classes that
// are added or modified in the git working tree (vs HEAD). Deleted files and
// non-test classes are skipped. projectDir is where to look for the project
// ("" = current directory). With commit set, the commit's own changes are used
// (and @IsTest is checked against the file as of that commit).
func changedTestRequest(projectDir, commit string) (sfapi.ApexTestRequest, error) {
	cs, _, err := resolveGitChanges(deploySelection{changed: commit == "", commit: commit, projectDir: projectDir}, "", nil)
	if err != nil {
		return sfapi.ApexTestRequest{}, err
	}
	var items []sfapi.ApexTestItem
	for _, p := range cs.Paths {
		p = strings.TrimSuffix(p, "-meta.xml") // a changed Foo.cls-meta.xml still means class Foo
		if !strings.HasSuffix(p, ".cls") {
			continue
		}
		var data []byte
		if commit != "" {
			var ok bool
			if data, ok = gitchange.ShowAt(filepath.Dir(p), commit, p); !ok {
				continue
			}
		} else if data, err = os.ReadFile(p); err != nil {
			continue
		}
		if !isTestRe.Match(data) {
			continue
		}
		items = append(items, sfapi.ApexTestItem{ClassName: strings.TrimSuffix(filepath.Base(p), ".cls")})
	}
	if len(items) == 0 {
		return sfapi.ApexTestRequest{}, fmt.Errorf("no changed Apex test classes (@IsTest) found in the git change set")
	}
	return sfapi.ApexTestRequest{Tests: items}, nil
}

// likePattern converts a '*' wildcard class name into a SOQL LIKE pattern,
// escaping the characters that are special in LIKE or string literals.
func likePattern(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch r {
		case '*':
			b.WriteByte('%')
		case '%', '_', '\\', '\'':
			b.WriteByte('\\')
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// mergeTestItems appends item to items, merging with an existing entry for the
// same class (a whole-class entry, i.e. no methods, wins).
func mergeTestItems(items []sfapi.ApexTestItem, idx map[string]int, item sfapi.ApexTestItem) []sfapi.ApexTestItem {
	i, ok := idx[item.ClassName]
	if !ok {
		idx[item.ClassName] = len(items)
		return append(items, item)
	}
	if len(items[i].TestMethods) == 0 || len(item.TestMethods) == 0 {
		items[i].TestMethods = nil
	} else {
		items[i].TestMethods = append(items[i].TestMethods, item.TestMethods...)
	}
	return items
}

// expandWildcardTests replaces class names containing '*' with the matching
// local (non-namespaced) Apex classes, queried via the Tooling API. A method
// part (Pattern*.method) is applied to every match.
func expandWildcardTests(ctx context.Context, client *sfapi.Client, items []sfapi.ApexTestItem) ([]sfapi.ApexTestItem, error) {
	wild := false
	for _, it := range items {
		if strings.Contains(it.ClassName, "*") {
			wild = true
			break
		}
	}
	if !wild {
		return items, nil
	}
	var out []sfapi.ApexTestItem
	idx := map[string]int{}
	for _, it := range items {
		if !strings.Contains(it.ClassName, "*") {
			out = mergeTestItems(out, idx, it)
			continue
		}
		soql := "SELECT Name FROM ApexClass WHERE NamespacePrefix = null AND Name LIKE '" +
			likePattern(it.ClassName) + "' ORDER BY Name"
		recs, _, err := client.QueryTooling(ctx, soql)
		if err != nil {
			return nil, fmt.Errorf("expanding %q: %w", it.ClassName, err)
		}
		if len(recs) == 0 {
			return nil, fmt.Errorf("no Apex class matches %q", it.ClassName)
		}
		for _, raw := range recs {
			var r struct{ Name string }
			if err := json.Unmarshal(raw, &r); err != nil {
				return nil, err
			}
			out = mergeTestItems(out, idx, sfapi.ApexTestItem{
				ClassName:   r.Name,
				TestMethods: append([]string(nil), it.TestMethods...),
			})
		}
	}
	return out, nil
}

// testReport selects which tables the final report contains.
type testReport struct {
	Coverage bool // -c
	Detailed bool // --detailed-coverage
	Concise  bool // --concise
}

type testOutput struct {
	*sfapi.ApexTestRun
	Coverage        []sfapi.ApexClassCoverage `json:"coverage,omitempty"`
	PerTestCoverage []sfapi.ApexTestCoverage  `json:"perTestCoverage,omitempty"`
	OrgWideCoverage *float64                  `json:"orgWideCoverage,omitempty"`
}

func runTests(ctx context.Context, req sfapi.ApexTestRequest, apiVersion string, rep testReport, asJSON, dryRun, async bool, wait time.Duration) error {
	org, err := auth.Resolve(targetOrg)
	if err != nil {
		return err
	}
	apiVersion = resolveAPIVersion(ctx, apiVersion, "", org)
	client := sfapi.New(org)
	if v := strings.TrimPrefix(apiVersion, "v"); v != "" {
		client.APIVersion = "v" + v
	}
	if wait > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, wait)
		defer cancel()
	}

	expanded := false
	for _, it := range req.Tests {
		if strings.Contains(it.ClassName, "*") {
			expanded = true
		}
	}
	req.Tests, err = expandWildcardTests(ctx, client, req.Tests)
	if err != nil {
		return err
	}
	if dryRun || expanded {
		// stderr keeps --json output on stdout clean
		if req.TestLevel != "" {
			fmt.Fprintf(os.Stderr, "Test level: %s\n", req.TestLevel)
		} else {
			fmt.Fprintf(os.Stderr, "Tests to run (%d classes):\n", len(req.Tests))
			for _, it := range req.Tests {
				if len(it.TestMethods) == 0 {
					fmt.Fprintf(os.Stderr, "  %s\n", it.ClassName)
				} else {
					fmt.Fprintf(os.Stderr, "  %s.%s\n", it.ClassName, strings.Join(it.TestMethods, ","))
				}
			}
		}
	}
	if dryRun {
		return nil
	}
	if async {
		id, err := client.EnqueueApexTests(ctx, req)
		if err != nil {
			return err
		}
		if asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(map[string]string{"testRunId": id})
		}
		hint := "sff test report " + id
		if targetOrg != "" {
			hint += " -o " + targetOrg
		}
		fmt.Printf("Test run queued in %s.\nTest Run Id: %s\nView the results with: %s\n", org.Username, id, hint)
		return nil
	}

	prog := progress.Start("running tests")
	var runID string
	hooks := &sfapi.ApexTestHooks{
		Enqueued: func(id string) { runID = id },
		Progress: func(state string) { prog.Update("running tests — " + state) },
	}
	streamed := !asJSON
	if streamed {
		hooks.Queued = func(classes []string) {
			var b strings.Builder
			fmt.Fprintf(&b, "Running %d test class(es):\n", len(classes))
			for _, c := range classes {
				fmt.Fprintf(&b, "  %s\n", c)
			}
			prog.Print(os.Stdout, b.String())
		}
	}
	run, err := client.RunApexTests(ctx, req, hooks)
	if err == nil && rep.Coverage {
		prog.Update("collecting code coverage")
	}
	var out testOutput
	if err == nil {
		out.ApexTestRun = run
		if rep.Coverage {
			err = addCoverage(ctx, client, &out, rep)
		}
	}
	prog.Stop()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			msg := fmt.Sprintf("timed out after %s; the test run may still be going in %s", fmtDuration(wait), org.Username)
			if runID != "" {
				msg += fmt.Sprintf("\nTest Run Id: %s — view the results with: sff test report %s", runID, runID)
			}
			return errors.New(msg)
		}
		return err
	}

	return emitTestOutput(out, rep, org, asJSON)
}

// addCoverage fetches the coverage tables the report asked for into out.
func addCoverage(ctx context.Context, client *sfapi.Client, out *testOutput, rep testReport) error {
	names := map[string]string{}
	for _, t := range out.Tests {
		names[t.ClassID] = t.ClassName
	}
	cr, err := client.ApexCoverage(ctx, names)
	if cr != nil {
		out.Coverage = cr.Classes
		if rep.Detailed {
			out.PerTestCoverage = cr.PerTest
		}
		if cr.OrgWide >= 0 {
			out.OrgWideCoverage = &cr.OrgWide
		}
	}
	return err
}

// emitTestOutput prints the report (JSON or tables); the exit code is 1 when
// any test failed.
func emitTestOutput(out testOutput, rep testReport, org *auth.Org, asJSON bool) error {
	run := out.ApexTestRun
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(out); err != nil {
			return err
		}
	} else {
		printTestRun(os.Stdout, out, rep, org, termWidth())
	}
	if run.Failed > 0 || len(run.Errors) > 0 {
		return &ExitError{Code: 1}
	}
	return nil
}

func newTestReportCmd() *cobra.Command {
	var runID, apiVersion string
	var coverage, detailed, concise, asJSON bool
	var f testListFlags
	cmd := &cobra.Command{
		Use:   "report [test-run-id]",
		Short: "Show the results of a past Apex test run by its Test Run Id",
		Long: "Print the report of an earlier test run (the \"Test Run Id\" from `sff test`, a\n" +
			"707… AsyncApexJob Id) in the same tables as `sff test`, like sf apex get test.\n" +
			"-c/--code-coverage adds coverage, --detailed-coverage per-test coverage,\n" +
			"--concise keeps only failures and the summary. Exits 1 if any test failed.\n" +
			"With no Id in an interactive terminal, pick the run from a list of recent test\n" +
			"runs (filters as in `sff test list`); the report is printed on Enter.\n\n" +
			"Note: coverage is read from the org's current ApexCodeCoverage data, which later\n" +
			"test runs overwrite, so it may not match what that run produced.",
		Example: `  sff test report 707G500001dI7V4
  sff test report -i 707G500001dI7V4 -c
  sff test report 707G500001dI7V4 -c --detailed-coverage
  sff test report 707G500001dI7V4 --concise --json
  sff test report                  # choose from recent runs
  sff test report --mine --since 1d -c`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				if runID != "" && runID != args[0] {
					return fmt.Errorf("pass the Test Run Id once, either as an argument or with -i")
				}
				runID = args[0]
			}
			if detailed && !coverage {
				return fmt.Errorf("--detailed-coverage requires -c/--code-coverage")
			}
			org, err := auth.Resolve(targetOrg)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if runID == "" {
				if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stderr.Fd())) {
					return fmt.Errorf("specify a Test Run Id (argument or -i; see `sff test list`), or run in a terminal to pick one")
				}
				runs, err := f.fetch(ctx, org, apiVersion)
				if err != nil {
					return err
				}
				if len(runs) == 0 {
					return fmt.Errorf("no test runs found")
				}
				rows := make([]string, len(runs))
				for i, r := range runs {
					rows[i] = testRunRow(r)
				}
				i, err := pickRow("Pick a test run to report on — "+org.Username, testRunHeader, rows)
				if err == errPickCancelled {
					return nil
				}
				if err != nil {
					return err
				}
				runID = runs[i].JobID
			}
			return runTestReport(ctx, org, runID, apiVersion, testReport{Coverage: coverage, Detailed: detailed, Concise: concise}, asJSON)
		},
	}
	cmd.Flags().StringVarP(&runID, "test-run-id", "i", "", "Test Run Id (707…)")
	addTestListFlags(cmd, &f, 30)
	cmd.Flags().BoolVarP(&coverage, "code-coverage", "c", false, "report code coverage of the classes the tests exercised")
	cmd.Flags().BoolVar(&detailed, "detailed-coverage", false, "with -c: also show, per test method, the coverage it achieved on each class")
	cmd.Flags().BoolVar(&concise, "concise", false, "print only failing tests (and the summary)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the result as JSON")
	cmd.Flags().StringVar(&apiVersion, "api-version", "", apiVersionUsage)
	addTargetOrgFlag(cmd)
	return cmd
}

func runTestReport(ctx context.Context, org *auth.Org, runID, apiVersion string, rep testReport, asJSON bool) error {
	apiVersion = resolveAPIVersion(ctx, apiVersion, "", org)
	client := sfapi.New(org)
	if v := strings.TrimPrefix(apiVersion, "v"); v != "" {
		client.APIVersion = "v" + v
	}
	prog := progress.Start("loading test run")
	run, err := client.GetApexTestRun(ctx, runID)
	out := testOutput{ApexTestRun: run}
	if err == nil && rep.Coverage {
		prog.Update("collecting code coverage")
		err = addCoverage(ctx, client, &out, rep)
	}
	prog.Stop()
	if err != nil {
		return err
	}
	switch run.Status {
	case "Queued", "Preparing", "Processing":
		fmt.Fprintf(os.Stderr, "Test run %s is still %s; showing the results so far.\n", run.JobID, run.Status)
	}
	return emitTestOutput(out, rep, org, asJSON)
}

// pctStr renders a coverage percentage like sf: whole numbers, never "100%"
// unless every line is covered.
func pctStr(covered, uncovered int) string {
	if uncovered == 0 {
		return "100%"
	}
	p := int(float64(covered)*100/float64(covered+uncovered) + 0.5)
	if p > 99 {
		p = 99
	}
	return fmt.Sprintf("%d%%", p)
}

func uncoveredStr(lines []int) string {
	const limit = 5
	var b strings.Builder
	for i, n := range lines {
		if i == limit {
			b.WriteString(",...")
			break
		}
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, "%d", n)
	}
	return b.String()
}

func testMessage(t sfapi.ApexTestOutcome) string {
	if t.StackTrace != "" {
		return t.Message + "\n" + t.StackTrace
	}
	return t.Message
}

func isTestFailure(t sfapi.ApexTestOutcome) bool { return t.Outcome != "Pass" && t.Outcome != "Skip" }

func ratePct(n, total int) string {
	if total == 0 {
		return "0%"
	}
	return fmt.Sprintf("%d%%", int(float64(n)*100/float64(total)+0.5))
}

// printTestRun prints the final report in the layout of sf apex run test:
// Test Results (or the detailed per-test coverage), coverage by class, summary.
func printTestRun(w io.Writer, out testOutput, rep testReport, org *auth.Org, width int) {
	run := out.ApexTestRun
	for _, e := range run.Errors {
		fmt.Fprintf(w, "✘ %s\n", e)
	}

	// Per-test rows (concise keeps failures only).
	var tests []sfapi.ApexTestOutcome
	for _, t := range run.Tests {
		if !rep.Concise || isTestFailure(t) {
			tests = append(tests, t)
		}
	}
	fmt.Fprintln(w)
	if rep.Detailed && out.Coverage != nil {
		byTest := map[string][]sfapi.ApexTestCoverage{}
		for _, c := range out.PerTestCoverage {
			k := c.TestClass + "." + c.TestMethod
			byTest[k] = append(byTest[k], c)
		}
		var rows [][]string
		for _, t := range tests {
			name := t.ClassName + "." + t.Method
			covs := byTest[name]
			if len(covs) == 0 {
				rows = append(rows, []string{name, "", t.Outcome, "", testMessage(t), fmt.Sprint(t.RunTimeMs)})
			}
			for _, c := range covs {
				rows = append(rows, []string{name, c.Target, t.Outcome, pctStr(c.LinesCovered, c.LinesUncovered), testMessage(t), fmt.Sprint(t.RunTimeMs)})
			}
		}
		if len(rows) > 0 {
			printTable(w, "Apex Code Coverage for Test Run "+run.JobID,
				[]string{"TEST NAME", "CLASS BEING TESTED", "OUTCOME", "PERCENT", "MESSAGE", "RUNTIME (MS)"}, rows, width)
			fmt.Fprint(w, "\n\n")
		}
	} else if len(tests) > 0 {
		var rows [][]string
		for _, t := range tests {
			rows = append(rows, []string{t.ClassName + "." + t.Method, t.Outcome, testMessage(t), fmt.Sprint(t.RunTimeMs)})
		}
		printTable(w, "Test Results", []string{"TEST NAME", "OUTCOME", "MESSAGE", "RUNTIME (MS)"}, rows, width)
		fmt.Fprint(w, "\n\n")
	}

	if out.Coverage != nil && !rep.Concise {
		var rows [][]string
		for _, c := range out.Coverage {
			rows = append(rows, []string{c.Name, pctStr(c.LinesCovered, c.LinesUncovered), uncoveredStr(c.UncoveredLines)})
		}
		printTable(w, "Apex Code Coverage by Class", []string{"CLASSES", "PERCENT", "UNCOVERED LINES"}, rows, width)
		fmt.Fprint(w, "\n\n")
	}

	ran := len(run.Tests)
	outcome := "Passed"
	if run.Failed > 0 || len(run.Errors) > 0 {
		outcome = "Failed"
	}
	rows := [][]string{
		{"Outcome", outcome},
		{"Tests Ran", fmt.Sprint(ran)},
		{"Pass Rate", ratePct(run.Passed, ran)},
		{"Fail Rate", ratePct(run.Failed, ran)},
		{"Skip Rate", ratePct(run.Skipped, ran)},
		{"Test Run Id", run.JobID},
		{"Test Setup Time", fmt.Sprintf("%d ms", run.SetupTimeMs)},
		{"Test Execution Time", fmt.Sprintf("%d ms", run.TestTimeMs)},
		{"Test Total Time", fmt.Sprintf("%d ms", run.SetupTimeMs+run.TestTimeMs)},
		{"Org Id", org.OrgID},
		{"Username", org.Username},
	}
	if out.OrgWideCoverage != nil {
		rows = append(rows, []string{"Org Wide Coverage", fmt.Sprintf("%d%%", int(*out.OrgWideCoverage+0.5))})
	}
	printTable(w, "Test Summary", []string{"NAME", "VALUE"}, rows, width)
}

// testListFlags are the filters shared by `test list` and the interactive
// picker of `test report`.
type testListFlags struct {
	limit                int
	status, since, until string
	mine                 bool
}

func addTestListFlags(cmd *cobra.Command, f *testListFlags, defLimit int) {
	cmd.Flags().IntVarP(&f.limit, "limit", "n", defLimit, "max test runs to list (newest first)")
	cmd.Flags().StringVar(&f.status, "status", "", "only runs with this status: Completed, Processing, Queued, Failed, Aborted…")
	cmd.Flags().StringVar(&f.since, "since", "", "only runs started since: 30m, 2h, 3d, 1w, today, yesterday or a date (2026-11-01)")
	cmd.Flags().StringVar(&f.until, "until", "", "only runs started up to this time (same formats as --since)")
	cmd.Flags().BoolVar(&f.mine, "mine", false, "only runs started by the target org's user")
}

// fetch lists the test runs matching the flags.
func (f *testListFlags) fetch(ctx context.Context, org *auth.Org, apiVersion string) ([]sfapi.ApexTestRunSummary, error) {
	o := sfapi.ApexTestRunListOptions{Limit: f.limit, Status: f.status}
	now := time.Now()
	var err error
	if f.since != "" {
		if o.Since, err = parseWhen(f.since, now); err != nil {
			return nil, fmt.Errorf("--since: %w", err)
		}
	}
	if f.until != "" {
		if o.Until, err = parseWhen(f.until, now); err != nil {
			return nil, fmt.Errorf("--until: %w", err)
		}
	}
	if f.mine {
		o.Username = org.Username
	}
	client := sfapi.New(org)
	if v := strings.TrimPrefix(resolveAPIVersion(ctx, apiVersion, "", org), "v"); v != "" {
		client.APIVersion = "v" + v
	}
	return client.ListApexTestRuns(ctx, o)
}

const testRunHeader = "ID                 STATUS      STARTED           TOOK    BY                     CLASSES  METHODS (failed)"

func testRunRow(r sfapi.ApexTestRunSummary) string {
	started, took := "-", "-"
	if !r.Started.IsZero() {
		started = r.Started.Local().Format("2006-01-02 15:04")
	}
	if r.TestTimeMs > 0 {
		took = (time.Duration(r.TestTimeMs) * time.Millisecond).Round(time.Second).String()
	} else if !r.Started.IsZero() && !r.Ended.IsZero() {
		took = r.Ended.Sub(r.Started).Round(time.Second).String()
	}
	return fmt.Sprintf("%-18s %-11s %-17s %-7s %-22s %-8s %d/%d (%d)", r.JobID, r.Status, started, took, r.User,
		fmt.Sprintf("%d/%d", r.ClassesCompleted, r.ClassesEnqueued), r.MethodsCompleted, r.MethodsEnqueued, r.MethodsFailed)
}

func newTestListCmd() *cobra.Command {
	var f testListFlags
	var apiVersion string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List recent Apex test runs",
		Long: "List the org's recent Apex test runs (ApexTestRunResult), newest first. Use the\n" +
			"Id with `sff test report <id>` to see the per-method results.",
		Example: `  sff test list
  sff test list --mine --since 1d
  sff test list --status Failed -n 50 -o pr-dev`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			org, err := auth.Resolve(targetOrg)
			if err != nil {
				return err
			}
			runs, err := f.fetch(cmd.Context(), org, apiVersion)
			if err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(runs)
			}
			if len(runs) == 0 {
				fmt.Println("No test runs found.")
				return nil
			}
			fmt.Println(testRunHeader)
			for _, r := range runs {
				fmt.Println(testRunRow(r))
			}
			return nil
		},
	}
	addTargetOrgFlag(cmd)
	addTestListFlags(cmd, &f, 20)
	cmd.Flags().StringVar(&apiVersion, "api-version", "", apiVersionUsage)
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON")
	return cmd
}
