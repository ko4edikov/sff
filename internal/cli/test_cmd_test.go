package cli

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/illiakochedykov/sff/pkg/sfapi"
)

func TestBuildTestRequest(t *testing.T) {
	req, err := buildTestRequest([]string{"A.m1,B", "A.m2", "C.x", "C"}, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []sfapi.ApexTestItem{
		{ClassName: "A", TestMethods: []string{"m1", "m2"}},
		{ClassName: "B"},
		{ClassName: "C"},
	}
	if !reflect.DeepEqual(req.Tests, want) {
		t.Fatalf("got %+v", req.Tests)
	}
	if r, err := buildTestRequest(nil, "runlocaltests"); err != nil || r.TestLevel != "RunLocalTests" {
		t.Fatalf("level: %+v %v", r, err)
	}
	if _, err := buildTestRequest(nil, ""); err == nil {
		t.Fatal("expected error with no selection")
	}
	if _, err := buildTestRequest(nil, "bogus"); err == nil {
		t.Fatal("expected error for bad level")
	}
}

func TestLikePattern(t *testing.T) {
	if got := likePattern("My*_Te'st*"); got != `My%\_Te\'st%` {
		t.Fatalf("got %q", got)
	}
}

func TestChangedTestRequest(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		c := exec.Command("git", args...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	write := func(rel, body string) {
		p := filepath.Join(dir, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("sfdx-project.json", `{"packageDirectories":[{"path":"force-app","default":true}],"sourceApiVersion":"62.0"}`)
	write("force-app/main/default/classes/Old.cls", "public class Old {}")
	run("init", "-q")
	run("add", ".")
	run("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "init")
	cls := "force-app/main/default/classes/"
	meta := `<?xml version="1.0"?><ApexClass xmlns="http://soap.sforce.com/2006/04/metadata"><apiVersion>62.0</apiVersion><status>Active</status></ApexClass>`
	write(cls+"FooTest.cls", "@isTest\nprivate class FooTest {}")
	write(cls+"FooTest.cls-meta.xml", meta)
	write(cls+"Foo.cls", "public class Foo {}")
	write(cls+"Foo.cls-meta.xml", meta)
	req, err := changedTestRequest(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Tests) != 1 || req.Tests[0].ClassName != "FooTest" {
		t.Fatalf("got %+v", req.Tests)
	}

	// The same changes, once committed, are selectable by --commit.
	run("add", ".")
	run("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "add tests")
	req, err = changedTestRequest(dir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Tests) != 1 || req.Tests[0].ClassName != "FooTest" {
		t.Fatalf("commit: got %+v", req.Tests)
	}
	if _, err := changedTestRequest(dir, "HEAD~1"); err == nil {
		t.Fatal("init commit has no test classes; want error")
	}
}

func TestTestRunRow(t *testing.T) {
	r := sfapi.ApexTestRunSummary{
		JobID: "707A", Status: "Completed", User: "Ann", TestTimeMs: 37000,
		ClassesEnqueued: 3, ClassesCompleted: 3, MethodsEnqueued: 17, MethodsCompleted: 17, MethodsFailed: 2,
	}
	row := testRunRow(r)
	for _, want := range []string{"707A", "Completed", "37s", "Ann", "3/3", "17/17 (2)"} {
		if !strings.Contains(row, want) {
			t.Errorf("row %q lacks %q", row, want)
		}
	}
	if row := testRunRow(sfapi.ApexTestRunSummary{JobID: "707B"}); !strings.Contains(row, " - ") {
		t.Errorf("zero times should render as '-': %q", row)
	}
}

func TestTestListFlagsFetchBadWhen(t *testing.T) {
	f := testListFlags{since: "nonsense"}
	if _, err := f.fetch(context.Background(), nil, ""); err == nil || !strings.Contains(err.Error(), "--since") {
		t.Fatalf("want --since error, got %v", err)
	}
}

func TestTestAsyncFlagValidation(t *testing.T) {
	for _, args := range [][]string{
		{"-n", "X", "--async", "-c"},
		{"-n", "X", "--async", "--concise"},
	} {
		cmd := newTestCmd()
		cmd.SetArgs(args)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--async") {
			t.Errorf("%v: want --async error, got %v", args, err)
		}
	}
}
