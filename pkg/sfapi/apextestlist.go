package sfapi

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// ApexTestRunSummary is one row of ApexTestRunResult — a past (or running)
// Apex test run. JobID is the Test Run Id accepted by GetApexTestRun.
type ApexTestRunSummary struct {
	JobID            string    `json:"jobId"`
	Status           string    `json:"status"`
	Started          time.Time `json:"started"`
	Ended            time.Time `json:"ended"`
	User             string    `json:"user"`
	ClassesEnqueued  int       `json:"classesEnqueued"`
	ClassesCompleted int       `json:"classesCompleted"`
	MethodsEnqueued  int       `json:"methodsEnqueued"`
	MethodsCompleted int       `json:"methodsCompleted"`
	MethodsFailed    int       `json:"methodsFailed"`
	TestTimeMs       int       `json:"testTimeMs"`
}

// ApexTestRunListOptions filters ListApexTestRuns. Zero values mean "no filter".
type ApexTestRunListOptions struct {
	Limit    int       // max rows (0 = 20)
	Since    time.Time // StartTime >= Since
	Until    time.Time // StartTime <= Until
	Status   string    // exact status, e.g. Completed, Processing, Failed
	Username string    // only runs started by this username
}

// ListApexTestRuns returns recent test runs, newest first.
func (c *Client) ListApexTestRuns(ctx context.Context, o ApexTestRunListOptions) ([]ApexTestRunSummary, error) {
	var where []string
	if !o.Since.IsZero() {
		where = append(where, "StartTime >= "+SOQLTime(o.Since))
	}
	if !o.Until.IsZero() {
		where = append(where, "StartTime <= "+SOQLTime(o.Until))
	}
	if o.Status != "" {
		where = append(where, "Status = '"+soqlEscape(o.Status)+"'")
	}
	if o.Username != "" {
		where = append(where, "User.Username = '"+soqlEscape(o.Username)+"'")
	}
	limit := o.Limit
	if limit <= 0 {
		limit = 20
	}
	soql := "SELECT AsyncApexJobId, Status, StartTime, EndTime, User.Name, ClassesEnqueued, ClassesCompleted, " +
		"MethodsEnqueued, MethodsCompleted, MethodsFailed, TestTime FROM ApexTestRunResult"
	if len(where) > 0 {
		soql += " WHERE " + strings.Join(where, " AND ")
	}
	soql += " ORDER BY StartTime DESC LIMIT " + strconv.Itoa(limit)

	recs, _, err := c.QueryTooling(ctx, soql)
	if err != nil {
		return nil, err
	}
	const layout = "2006-01-02T15:04:05.000-0700"
	out := make([]ApexTestRunSummary, 0, len(recs))
	for _, r := range recs {
		var row struct {
			AsyncApexJobID   string `json:"AsyncApexJobId"`
			Status           string
			StartTime        string
			EndTime          string
			User             *struct{ Name string }
			ClassesEnqueued  int
			ClassesCompleted int
			MethodsEnqueued  int
			MethodsCompleted int
			MethodsFailed    int
			TestTime         *float64
		}
		if err := json.Unmarshal(r, &row); err != nil {
			return nil, err
		}
		s := ApexTestRunSummary{
			JobID: row.AsyncApexJobID, Status: row.Status,
			ClassesEnqueued: row.ClassesEnqueued, ClassesCompleted: row.ClassesCompleted,
			MethodsEnqueued: row.MethodsEnqueued, MethodsCompleted: row.MethodsCompleted,
			MethodsFailed: row.MethodsFailed,
		}
		if row.User != nil {
			s.User = row.User.Name
		}
		if row.TestTime != nil {
			s.TestTimeMs = int(*row.TestTime)
		}
		s.Started, _ = time.Parse(layout, row.StartTime)
		s.Ended, _ = time.Parse(layout, row.EndTime)
		out = append(out, s)
	}
	return out, nil
}
