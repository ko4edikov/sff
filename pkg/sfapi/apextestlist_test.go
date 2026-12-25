package sfapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/illiakochedykov/sff/pkg/auth"
)

func testClientFor(srv *httptest.Server) *Client {
	return &Client{Org: &auth.Org{InstanceURL: srv.URL, AccessToken: "tok"}, APIVersion: "v60.0", HTTP: srv.Client()}
}

func TestEnqueueApexTests(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/tooling/runTestsAsynchronous") {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		b := make([]byte, 512)
		n, _ := r.Body.Read(b)
		body = string(b[:n])
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`"707xx0000000001"`))
	}))
	t.Cleanup(srv.Close)
	id, err := testClientFor(srv).EnqueueApexTests(context.Background(),
		ApexTestRequest{Tests: []ApexTestItem{{ClassName: "MyTest"}}})
	if err != nil || id != "707xx0000000001" {
		t.Fatalf("id=%q err=%v", id, err)
	}
	if !strings.Contains(body, `"className":"MyTest"`) {
		t.Errorf("request body = %s", body)
	}
}

func TestEnqueueApexTests_Error(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`[{"errorCode":"INVALID_INPUT","message":"bad"}]`))
	}))
	t.Cleanup(srv.Close)
	if _, err := testClientFor(srv).EnqueueApexTests(context.Background(), ApexTestRequest{TestLevel: "RunLocalTests"}); err == nil {
		t.Fatal("expected error")
	}
}

func TestListApexTestRuns(t *testing.T) {
	var q string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q = r.URL.Query().Get("q")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"totalSize":2,"done":true,"records":[
{"AsyncApexJobId":"707A","Status":"Completed","StartTime":"2026-11-28T17:54:00.000+0000","EndTime":"2026-11-28T17:55:00.000+0000","User":{"Name":"Ann"},"ClassesEnqueued":3,"ClassesCompleted":3,"MethodsEnqueued":10,"MethodsCompleted":10,"MethodsFailed":2,"TestTime":1500},
{"AsyncApexJobId":"707B","Status":"Processing","StartTime":null,"EndTime":null,"User":null,"ClassesEnqueued":1,"ClassesCompleted":0,"MethodsEnqueued":4,"MethodsCompleted":0,"MethodsFailed":0,"TestTime":null}]}`))
	}))
	t.Cleanup(srv.Close)
	runs, err := testClientFor(srv).ListApexTestRuns(context.Background(), ApexTestRunListOptions{
		Limit: 5, Status: "Completed", Username: "a@b.c", Since: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"FROM ApexTestRunResult", "Status = 'Completed'", "User.Username = 'a@b.c'",
		"StartTime >= ", "ORDER BY StartTime DESC LIMIT 5"} {
		if !strings.Contains(q, want) {
			t.Errorf("soql %q lacks %q", q, want)
		}
	}
	if len(runs) != 2 {
		t.Fatalf("got %d runs", len(runs))
	}
	a := runs[0]
	if a.JobID != "707A" || a.User != "Ann" || a.MethodsFailed != 2 || a.TestTimeMs != 1500 ||
		a.Started.IsZero() || a.Ended.Sub(a.Started) != time.Minute {
		t.Errorf("run A = %+v", a)
	}
	if b := runs[1]; b.JobID != "707B" || b.User != "" || !b.Started.IsZero() || b.TestTimeMs != 0 {
		t.Errorf("run B = %+v", b)
	}
}

func TestRunApexTests_Enqueued(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/tooling/runTestsAsynchronous"):
			_, _ = w.Write([]byte(`"707Z"`))
		default: // queue items never finish; the context times out
			_, _ = w.Write([]byte(`{"totalSize":0,"done":true,"records":[]}`))
		}
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	var got string
	_, err := testClientFor(srv).RunApexTests(ctx, ApexTestRequest{TestLevel: "RunLocalTests"},
		&ApexTestHooks{Enqueued: func(id string) { got = id }})
	if err == nil {
		t.Fatal("expected context error")
	}
	if got != "707Z" {
		t.Errorf("Enqueued id = %q", got)
	}
}
