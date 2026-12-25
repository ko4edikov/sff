package sfapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/illiakochedykov/sff/pkg/auth"
)

// jobServer is a scriptable Bulk API 2.0 query job endpoint.
type jobServer struct {
	*httptest.Server
	mu        sync.Mutex
	states    []string // successive GET .../JOB1 states; the last one repeats
	failGets  int32    // first N GETs of the job answer 503
	failChunk int32    // first N downloads of chunk c1 answer 503
	patches   []string // PATCH bodies received
	deletes   int
	gets      int32
}

func newJobServer(states ...string) *jobServer {
	js := &jobServer{states: states}
	mux := http.NewServeMux()
	const base = "/services/data/v60.0/jobs/query"
	mux.HandleFunc(base, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":"JOB1","state":"UploadComplete"}`)
	})
	mux.HandleFunc(base+"/JOB1", func(w http.ResponseWriter, r *http.Request) {
		js.mu.Lock()
		defer js.mu.Unlock()
		switch r.Method {
		case http.MethodPatch:
			var b bytes.Buffer
			b.ReadFrom(r.Body)
			js.patches = append(js.patches, b.String())
			fmt.Fprint(w, `{"id":"JOB1","state":"Aborted"}`)
		case http.MethodDelete:
			js.deletes++
			w.WriteHeader(http.StatusNoContent)
		default:
			n := atomic.AddInt32(&js.gets, 1)
			if n <= js.failGets {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			i := int(n - js.failGets - 1)
			if i >= len(js.states) {
				i = len(js.states) - 1
			}
			st := js.states[i]
			msg := ""
			if st == "Failed" {
				msg = "boom"
			}
			fmt.Fprintf(w, `{"id":"JOB1","state":%q,"numberRecordsProcessed":6,"errorMessage":%q}`, st, msg)
		}
	})
	mux.HandleFunc(base+"/JOB1/resultPages", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"done":true,"nextRecordsUrl":null,"resultChunks":[{"resultLink":"/jobs/query/JOB1/results?locator=c0"},{"resultLink":"/jobs/query/JOB1/results?locator=c1"}]}`)
	})
	var c1fails int32
	mux.HandleFunc(base+"/JOB1/results", func(w http.ResponseWriter, r *http.Request) {
		loc := r.URL.Query().Get("locator")
		if loc == "c1" && atomic.AddInt32(&c1fails, 1) <= atomic.LoadInt32(&js.failChunk) {
			http.Error(w, "unavailable", http.StatusBadGateway)
			return
		}
		w.Header().Set("Sforce-NumberOfRecords", "3")
		fmt.Fprint(w, "\"Id\"\n")
		for k := 0; k < 3; k++ {
			fmt.Fprintf(w, "\"%s-%d\"\n", loc, k)
		}
	})
	js.Server = httptest.NewServer(mux)
	return js
}

func (js *jobServer) client() *Client {
	return New(&auth.Org{InstanceURL: js.URL, AccessToken: "t"})
}

func (js *jobServer) patchCount() int {
	js.mu.Lock()
	defer js.mu.Unlock()
	return len(js.patches)
}

var fast = BulkQueryOptions{PollInterval: time.Millisecond, MaxOffline: 5 * time.Second}

func TestStartWaitDownloadSeparately(t *testing.T) {
	js := newJobServer("InProgress", "InProgress", "JobComplete")
	defer js.Close()
	c := js.client()
	ctx := context.Background()
	job, err := c.StartBulkQuery(ctx, "select Id from x")
	if err != nil || job.ID != "JOB1" {
		t.Fatalf("%+v %v", job, err)
	}
	var seen []string
	opts := fast
	opts.OnStatus = func(s BulkQueryStatus) { seen = append(seen, s.State) }
	done, err := c.WaitBulkQuery(ctx, job.ID, opts)
	if err != nil || done.State != "JobComplete" || len(seen) != 3 {
		t.Fatalf("%+v %v %v", done, err, seen)
	}
	var buf bytes.Buffer
	rows, err := c.DownloadBulkQuery(ctx, job.ID, &buf, BulkQueryOptions{Concurrency: 2})
	if err != nil || rows != 6 || !strings.HasPrefix(buf.String(), "\"Id\"\n\"c0-0\"") || strings.Count(buf.String(), "\"Id\"") != 1 {
		t.Fatalf("rows=%d err=%v\n%s", rows, err, buf.String())
	}
	// A finished job can be downloaded again (a fresh destination).
	buf.Reset()
	if rows, err := c.DownloadBulkQuery(ctx, job.ID, &buf, BulkQueryOptions{Concurrency: 2}); err != nil || rows != 6 {
		t.Fatalf("second download: %d %v", rows, err)
	}
}

func TestWaitCancelDoesNotAbortJob(t *testing.T) {
	js := newJobServer("InProgress")
	defer js.Close()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(30 * time.Millisecond); cancel() }()
	if _, err := js.client().WaitBulkQuery(ctx, "JOB1", fast); !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v", err)
	}
	if js.patchCount() != 0 {
		t.Fatal("WaitBulkQuery must never abort the job")
	}
}

func TestWaitRetriesTransientFailures(t *testing.T) {
	js := newJobServer("JobComplete")
	js.failGets = 3
	defer js.Close()
	if st, err := js.client().WaitBulkQuery(context.Background(), "JOB1", fast); err != nil || st.State != "JobComplete" {
		t.Fatalf("%+v %v", st, err)
	}
	// Without MaxOffline the first 503 is an error.
	js2 := newJobServer("JobComplete")
	js2.failGets = 1
	defer js2.Close()
	if _, err := js2.client().WaitBulkQuery(context.Background(), "JOB1", BulkQueryOptions{PollInterval: time.Millisecond}); err == nil {
		t.Fatal("expected an error without retries")
	}
}

func TestWaitOfflineGivesUpButLeavesJob(t *testing.T) {
	js := newJobServer("JobComplete")
	js.failGets = 1 << 30
	defer js.Close()
	opts := BulkQueryOptions{PollInterval: time.Millisecond, MaxOffline: 30 * time.Millisecond}
	if _, err := js.client().WaitBulkQuery(context.Background(), "JOB1", opts); !errors.Is(err, ErrBulkOffline) {
		t.Fatalf("err=%v", err)
	}
	if js.patchCount() != 0 {
		t.Fatal("job must not be aborted when offline")
	}
	// A dead server (connection refused) is the same.
	c := js.client()
	js.Close()
	if _, err := c.WaitBulkQuery(context.Background(), "JOB1", opts); !errors.Is(err, ErrBulkOffline) {
		t.Fatalf("closed server: err=%v", err)
	}
}

func TestDownloadRetriesChunk(t *testing.T) {
	js := newJobServer("JobComplete")
	js.failChunk = 2
	defer js.Close()
	var buf bytes.Buffer
	opts := fast
	opts.Concurrency = 2
	rows, err := js.client().DownloadBulkQuery(context.Background(), "JOB1", &buf, opts)
	if err != nil || rows != 6 || !strings.Contains(buf.String(), "c1-2") {
		t.Fatalf("rows=%d err=%v\n%s", rows, err, buf.String())
	}
}

func TestFailedJobAndBulkQueryAbortRules(t *testing.T) {
	js := newJobServer("Failed")
	defer js.Close()
	c := js.client()
	_, err := c.WaitBulkQuery(context.Background(), "JOB1", fast)
	var je *BulkJobError
	if !errors.As(err, &je) || je.Job.ErrorMessage != "boom" {
		t.Fatalf("err=%v", err)
	}
	// BulkQuery on a job that already failed has nothing to abort.
	if _, err := c.BulkQuery(context.Background(), "select Id from x", &bytes.Buffer{}, fast); err == nil || js.patchCount() != 0 {
		t.Fatalf("err=%v patches=%d", err, js.patchCount())
	}
	// BulkQuery cancelled mid-way still aborts the job it created (old behaviour).
	js2 := newJobServer("InProgress")
	defer js2.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if _, err := js2.client().BulkQuery(ctx, "select Id from x", &bytes.Buffer{}, fast); err == nil {
		t.Fatal("expected cancellation")
	}
	if js2.patchCount() != 1 || !strings.Contains(js2.patches[0], "Aborted") {
		t.Fatalf("patches=%v", js2.patches)
	}
}

func TestAbortDeleteAndNotFound(t *testing.T) {
	js := newJobServer("JobComplete")
	defer js.Close()
	c := js.client()
	ctx := context.Background()
	if err := c.AbortBulkQuery(ctx, "JOB1"); err != nil || js.patchCount() != 1 {
		t.Fatalf("abort: %v", err)
	}
	if err := c.DeleteBulkQuery(ctx, "JOB1"); err != nil || js.deletes != 1 {
		t.Fatalf("delete: %v", err)
	}
	if _, err := c.BulkQueryJob(ctx, "NOPE"); !errors.Is(err, ErrBulkJobNotFound) {
		t.Fatalf("not found: %v", err)
	}
	if err := c.DeleteBulkQuery(ctx, "NOPE"); !errors.Is(err, ErrBulkJobNotFound) {
		t.Fatalf("delete not found: %v", err)
	}
}
