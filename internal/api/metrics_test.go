package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"testing"

	"github.com/autobutler-org/factory/internal/dora"
)

// A scripted history through the API: two items' pull requests, a deployment
// that ships one, a failed deployment, and the deployment that ships the
// other and recovers.
func TestDoraMetrics(t *testing.T) {
	c, _ := newEnqueueServer(t)
	const window = "repo=o/app&from=2026-11-02T00:00:00Z&to=2026-11-09T00:00:00Z"
	output := func(title, n, firstCommit, merged string) string {
		t.Helper()
		item := c.enqueue(`{"title":"` + title + `","repos":["o/app"]}`).Item
		body := fmt.Sprintf(`{"repo":"o/app","kind":"pull_request","url":"https://codehost.test/o/app/pull/%s","status":"merged","first_commit_at":%q,"merged_at":%q}`, n, firstCommit, merged)
		if resp := c.do(http.MethodPost, "/api/v1/work/"+item.ID+"/outputs", body, nil); resp.StatusCode != http.StatusOK {
			t.Fatalf("record output %s: %d", n, resp.StatusCode)
		}
		return item.ID
	}
	deploy := func(id, status, finished string) {
		t.Helper()
		body := fmt.Sprintf(`{"repo":"o/app","environment":"production","status":%q,"finished_at":%q,"external_id":%q}`, status, finished, id)
		if resp := c.do(http.MethodPost, "/api/v1/deployments", body, nil); resp.StatusCode != http.StatusOK {
			t.Fatalf("deploy %s: %d", id, resp.StatusCode)
		}
	}
	get := func(query string) (int, dora.Report) {
		t.Helper()
		var r dora.Report
		resp := c.do(http.MethodGet, "/api/v1/metrics/dora?"+query, "", &r)
		return resp.StatusCode, r
	}

	// Before any deployment: lead time to the merge, and what is missing.
	a := output("a", "1", "2026-11-02T06:00:00Z", "2026-11-02T08:00:00Z")
	if status, r := get(window); status != http.StatusOK || r.Total.LeadTimeEnd != dora.EndMerged || len(r.Missing) != 1 || r.Total.DeploymentFrequency != nil {
		t.Fatalf("no deployments = %d %+v, want partial lead time and a note", status, r)
	}

	deploy("d1", "success", "2026-11-02T10:00:00Z")
	b := output("b", "2", "2026-11-03T00:00:00Z", "2026-11-03T10:00:00Z")
	deploy("d2", "failure", "2026-11-03T11:00:00Z")
	deploy("d3", "success", "2026-11-03T12:00:00Z")

	status, r := get(window)
	if status != http.StatusOK {
		t.Fatalf("GET = %d", status)
	}
	m := r.Total
	hour := 3600.0
	checks := []struct {
		what      string
		got, want any
	}{
		{"deployments", m.Deployments, 2},
		{"frequency", *m.DeploymentFrequency, 2.0 / 7},
		{"lead time", *m.LeadTime, dora.Quantiles{Count: 2, Median: 4 * hour, P90: 12 * hour}},
		{"release", *m.Segments[dora.SegmentRelease], dora.Quantiles{Count: 2, Median: 2 * hour, P90: 2 * hour}},
		{"review", m.Segments[dora.SegmentReview].Count, 2},
		{"change failure rate", *m.ChangeFailureRate, 1.0 / 3},
		{"recovery", *m.RecoveryTime, dora.Quantiles{Count: 1, Median: hour, P90: hour}},
		// The items were created now, outside the window.
		{"rework", m.ReworkRate, (*float64)(nil)},
		{"missing", r.Missing, []string{}},
	}
	for _, c := range checks {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("%s = %v, want %v", c.what, c.got, c.want)
		}
	}
	if len(m.Items) != 2 || !contains(m.Items, a) || !contains(m.Items, b) {
		t.Errorf("items = %v, want %s and %s", m.Items, a, b)
	}

	// Backfill: later history outside the window leaves it as it was.
	before, _ := json.Marshal(r)
	deploy("d4", "success", "2026-11-12T12:00:00Z")
	_, again := get(window)
	if after, _ := json.Marshal(again); string(after) != string(before) {
		t.Errorf("the same window later:\n%s\nwant\n%s", after, before)
	}

	// Weeks split the window; claimant kinds group what nobody claimed as none.
	if _, weeks := get("repo=o/app&from=2026-11-02T00:00:00Z&to=2026-11-16T00:00:00Z&group_by=week"); len(weeks.Groups) != 2 ||
		weeks.Groups[0].Group != "2026-11-02" || weeks.Groups[0].Deployments != 2 || weeks.Groups[1].Deployments != 1 {
		t.Errorf("by week = %+v", weeks.Groups)
	}
	if _, kinds := get(window + "&group_by=claimant_kind"); len(kinds.Groups) != 1 || kinds.Groups[0].Group != dora.None || kinds.Groups[0].Deployments != 2 {
		t.Errorf("by claimant kind = %+v", kinds.Groups)
	}

	for _, query := range []string{
		"from=2026-11-02T00:00:00Z",
		"repo=o/app&from=yesterday",
		"repo=o/app&from=2026-11-09T00:00:00Z&to=2026-11-02T00:00:00Z",
		"repo=o/app&group_by=repo",
	} {
		var e apiError
		if resp := c.do(http.MethodGet, "/api/v1/metrics/dora?"+query, "", &e); resp.StatusCode != http.StatusUnprocessableEntity || e.Error.Code != "invalid_request" {
			t.Errorf("GET ?%s = %d %s, want 422 invalid_request", query, resp.StatusCode, e.Error.Code)
		}
	}
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
