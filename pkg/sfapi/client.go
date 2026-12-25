// Package sfapi is a thin Salesforce REST client built on the credentials read
// by pkg/auth. It transparently refreshes an expired access token once on
// a 401 and retries the request.
package sfapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/illiakochedykov/sff/pkg/auth"
)

// DefaultAPIVersion is used when none is specified. Salesforce keeps old
// versions available, so a slightly conservative default is safe.
const DefaultAPIVersion = "v60.0"

// DefaultBatchConcurrency is how many composite/batch HTTP calls a query may
// keep in flight at once when accelerating pagination.
const DefaultBatchConcurrency = 10

// Client issues authenticated REST calls against a single org.
type Client struct {
	Org        *auth.Org
	APIVersion string
	HTTP       *http.Client
	// BatchConcurrency bounds the number of concurrent composite/batch calls
	// used to accelerate multi-page queries. Zero or less falls back to
	// DefaultBatchConcurrency.
	BatchConcurrency int
	// AllRows makes queries use queryAll (and Bulk operation "queryAll"), so
	// soft-deleted (IsDeleted = true) and archived records are returned too.
	AllRows bool
}

// New returns a Client for org using the default API version.
func New(org *auth.Org) *Client {
	return &Client{
		Org:              org,
		APIVersion:       DefaultAPIVersion,
		HTTP:             http.DefaultClient,
		BatchConcurrency: DefaultBatchConcurrency,
	}
}

// do executes an authenticated request against an instance-relative path
// (e.g. "/services/data/v60.0/query/?q=..."). On a 401 it refreshes the token
// once and retries. The caller owns closing the returned body.
func (c *Client) do(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	used := c.Org.Token()
	resp, err := c.send(ctx, method, path, body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusUnauthorized {
		return resp, nil
	}

	// Token likely expired: refresh once and retry.
	resp.Body.Close()
	if body != nil {
		// A retry needs a fresh body; callers that pass a non-nil body must use
		// doRetryable instead. Guard against silently re-sending an empty body.
		return nil, fmt.Errorf("got 401 and request body is not replayable")
	}
	if rerr := c.Org.RefreshIfStale(ctx, used); rerr != nil {
		return nil, fmt.Errorf("token refresh after 401: %w", rerr)
	}
	return c.send(ctx, method, path, nil)
}

// requestJSON sends method to path with an optional JSON body and returns the
// response status and body bytes. Unlike do, it can replay the request after a
// 401 refresh because it holds the body as bytes (do refuses to re-send a
// non-nil body). A nil body is sent without a Content-Type.
func (c *Client) requestJSON(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	send := func() (*http.Response, error) {
		var r io.Reader
		if body != nil {
			r = bytes.NewReader(body)
		}
		return c.send(ctx, method, path, r)
	}

	used := c.Org.Token()
	resp, err := send()
	if err != nil {
		return 0, nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		resp.Body.Close()
		if rerr := c.Org.RefreshIfStale(ctx, used); rerr != nil {
			return 0, nil, fmt.Errorf("token refresh after 401: %w", rerr)
		}
		if resp, err = send(); err != nil {
			return 0, nil, err
		}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, data, nil
}

func (c *Client) send(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	url := strings.TrimRight(c.Org.InstanceURL, "/") + path
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Org.Token())
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.HTTP.Do(req)
}

// apiError extracts Salesforce's error array into a readable message.
func apiError(status int, body []byte) error {
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		msg = http.StatusText(status)
	}
	return fmt.Errorf("salesforce API error (%d): %s", status, msg)
}

// LatestAPIVersion returns the highest API version ("v64.0") the org's instance
// supports, from its public /services/data/ listing (no token needed).
func LatestAPIVersion(ctx context.Context, org *auth.Org) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(org.InstanceURL, "/")+"/services/data/", nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("list API versions: %s", resp.Status)
	}
	var versions []struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&versions); err != nil {
		return "", err
	}
	best, bestNum := "", -1.0
	for _, v := range versions {
		if n, err := strconv.ParseFloat(v.Version, 64); err == nil && n > bestNum {
			best, bestNum = v.Version, n
		}
	}
	if best == "" {
		return "", fmt.Errorf("no API versions listed")
	}
	return "v" + best, nil
}
