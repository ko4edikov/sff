package sfapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// Bulk API 2.0 query jobs live on the server, independent of the client that
// created them. StartBulkQuery / BulkQueryJob / WaitBulkQuery / DownloadBulkQuery /
// AbortBulkQuery / DeleteBulkQuery expose the steps separately so a caller can
// keep the job id, lose its connection (or exit) and come back to the same job
// later. BulkQuery composes them and aborts the job on failure.

var (
	// ErrBulkOffline is returned by WaitBulkQuery and DownloadBulkQuery when
	// transient failures lasted longer than BulkQueryOptions.MaxOffline. The job is
	// untouched on the server; call again later with the same job id.
	ErrBulkOffline = errors.New("no connection to the org")
	// ErrBulkJobNotFound means the server no longer has the job (expired or deleted).
	ErrBulkJobNotFound = errors.New("bulk query job not found")
)

func (c *Client) bulkBase() string {
	return fmt.Sprintf("/services/data/%s/jobs/query", c.APIVersion)
}

// BulkJobError is returned by WaitBulkQuery when the job ended as Failed or Aborted.
type BulkJobError struct{ Job BulkQueryStatus }

func (e *BulkJobError) Error() string {
	return fmt.Sprintf("bulk query job %s %s: %s", e.Job.ID, strings.ToLower(e.Job.State), e.Job.ErrorMessage)
}

// StartBulkQuery creates a query job (operation queryAll when c.AllRows) and
// returns its initial status. The job runs on the server from here on.
func (c *Client) StartBulkQuery(ctx context.Context, soql string) (BulkQueryStatus, error) {
	operation := "query"
	if c.AllRows {
		operation = "queryAll" // include soft-deleted and archived records
	}
	body, _ := json.Marshal(map[string]string{
		"operation":   operation,
		"query":       soql,
		"contentType": "CSV",
		"lineEnding":  "LF",
	})
	status, data, err := c.requestJSON(ctx, http.MethodPost, c.bulkBase(), body)
	if err != nil {
		return BulkQueryStatus{}, err
	}
	if status/100 != 2 {
		return BulkQueryStatus{}, apiError(status, data)
	}
	return decodeJob(data)
}

// BulkQueryJob returns the job's current status (one request, no retries).
// It returns ErrBulkJobNotFound when the server does not know the job.
func (c *Client) BulkQueryJob(ctx context.Context, jobID string) (BulkQueryStatus, error) {
	status, data, err := c.requestJSON(ctx, http.MethodGet, c.bulkBase()+"/"+jobID, nil)
	if err != nil {
		return BulkQueryStatus{}, err
	}
	if status == http.StatusNotFound {
		return BulkQueryStatus{}, ErrBulkJobNotFound
	}
	if status/100 != 2 {
		return BulkQueryStatus{}, statusError(status, data)
	}
	return decodeJob(data)
}

func decodeJob(data []byte) (BulkQueryStatus, error) {
	var job BulkQueryStatus
	if err := json.Unmarshal(data, &job); err != nil {
		return job, fmt.Errorf("decode bulk job: %w", err)
	}
	return job, nil
}

// WaitBulkQuery polls the job until it reaches a terminal state. It returns
// the status with a nil error for JobComplete, and an error for Failed/Aborted.
// Cancelling ctx stops waiting but never touches the job. Transient failures are
// retried for up to opts.MaxOffline (then ErrBulkOffline).
func (c *Client) WaitBulkQuery(ctx context.Context, jobID string, opts BulkQueryOptions) (BulkQueryStatus, error) {
	if opts.PollInterval <= 0 {
		opts.PollInterval = 2 * time.Second
	}
	var job BulkQueryStatus
	for {
		err := retryTransient(ctx, opts, func() error {
			var err error
			job, err = c.BulkQueryJob(ctx, jobID)
			return err
		})
		if err != nil {
			return job, err
		}
		if opts.OnStatus != nil {
			opts.OnStatus(job)
		}
		switch job.State {
		case "JobComplete":
			return job, nil
		case "Failed", "Aborted":
			return job, &BulkJobError{Job: job}
		}
		select {
		case <-ctx.Done():
			return job, ctx.Err()
		case <-time.After(opts.PollInterval):
		}
	}
}

// DownloadBulkQuery streams the CSV result of a completed job to w (one header
// line, then rows) and returns the number of data rows written. It can be
// called again for the same job (results stay on the server until the job
// expires or is deleted); a retry re-downloads from the start, so w should be
// a fresh destination. Transient failures of a chunk are retried for up to
// opts.MaxOffline (then ErrBulkOffline).
func (c *Client) DownloadBulkQuery(ctx context.Context, jobID string, w io.Writer, opts BulkQueryOptions) (int64, error) {
	base := c.bulkBase()
	var links []string
	if err := retryTransient(ctx, opts, func() error {
		var err error
		links, err = c.bulkResultLinks(ctx, base, jobID)
		return err
	}); err != nil {
		return 0, err
	}
	if links == nil || opts.Concurrency == 1 {
		return c.bulkWalkLocators(ctx, base, jobID, w, opts)
	}
	return c.bulkDownloadParallel(ctx, links, w, opts)
}

// AbortBulkQuery asks the server to abort a running job (it keeps its record
// and can still be deleted).
func (c *Client) AbortBulkQuery(ctx context.Context, jobID string) error {
	status, data, err := c.requestJSON(ctx, http.MethodPatch, c.bulkBase()+"/"+jobID, []byte(`{"state":"Aborted"}`))
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return ErrBulkJobNotFound
	}
	if status/100 != 2 {
		return apiError(status, data)
	}
	return nil
}

// DeleteBulkQuery deletes a finished job and its results from the server.
func (c *Client) DeleteBulkQuery(ctx context.Context, jobID string) error {
	status, data, err := c.requestJSON(ctx, http.MethodDelete, c.bulkBase()+"/"+jobID, nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return ErrBulkJobNotFound
	}
	if status/100 != 2 {
		return apiError(status, data)
	}
	return nil
}

// transientError marks a failure worth retrying (429 / 5xx).
type transientError struct{ err error }

func (e *transientError) Error() string { return e.err.Error() }
func (e *transientError) Unwrap() error { return e.err }

// statusError is apiError, flagged as transient for 429 and 5xx.
func statusError(status int, body []byte) error {
	err := apiError(status, body)
	if status == http.StatusTooManyRequests || status >= 500 {
		return &transientError{err}
	}
	return err
}

func isTransient(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	var te *transientError
	var ne net.Error
	return errors.As(err, &te) || errors.As(err, &ne) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.Is(err, os.ErrDeadlineExceeded)
}

// retryTransient runs fn, retrying transient failures with exponential backoff
// (opts.PollInterval doubling up to 30 s) until opts.MaxOffline has passed since
// the first failure, then returns ErrBulkOffline wrapping the last error.
func retryTransient(ctx context.Context, opts BulkQueryOptions, fn func() error) error {
	delay := opts.PollInterval
	if delay <= 0 {
		delay = 2 * time.Second
	}
	var since time.Time
	for {
		err := fn()
		if err == nil || !isTransient(ctx, err) || opts.MaxOffline <= 0 {
			return err
		}
		if since.IsZero() {
			since = time.Now()
		}
		if time.Since(since) >= opts.MaxOffline {
			return fmt.Errorf("%w: %v", ErrBulkOffline, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		if delay *= 2; delay > 30*time.Second {
			delay = 30 * time.Second
		}
	}
}
