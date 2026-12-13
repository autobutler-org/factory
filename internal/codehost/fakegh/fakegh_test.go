package fakegh

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	repo  = "o/r"
	token = "tok"
)

// call makes one request and decodes the JSON reply.
func call(t *testing.T, s *Server, method, path, body string) (int, any) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, s.URL+"/repos/"+repo+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("%s %s: body %q is not JSON: %v", method, path, data, err)
	}
	return resp.StatusCode, out
}

func hasKeys(t *testing.T, what string, v any, keys ...string) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s = %v, want an object", what, v)
	}
	for _, k := range keys {
		if _, ok := m[k]; !ok {
			t.Errorf("%s has no %q: %v", what, k, m)
		}
	}
	return m
}

func list(t *testing.T, what string, v any, n int) []any {
	t.Helper()
	l, ok := v.([]any)
	if !ok || len(l) != n {
		t.Fatalf("%s = %v, want %d items", what, v, n)
	}
	return l
}

func TestContract(t *testing.T) {
	s := New(t, repo, token)

	code, got := call(t, s, http.MethodGet, "", "")
	if code != http.StatusOK || hasKeys(t, "repo", got, "default_branch")["default_branch"] != "main" {
		t.Errorf("GET repo = %d %v", code, got)
	}

	code, got = call(t, s, http.MethodPost, "/pulls", `{"title":"t","body":"b","head":"0f3c2a9e_x","base":"main"}`)
	if code != http.StatusCreated {
		t.Errorf("POST pulls = %d, want 201", code)
	}
	pr := hasKeys(t, "pull", got, "number", "html_url", "state", "created_at", "head", "base")
	hasKeys(t, "pull head", pr["head"], "ref")
	if pr["number"] != 1.0 || pr["state"] != "open" {
		t.Errorf("pull = %v, want open #1", pr)
	}
	if code, _ := call(t, s, http.MethodPost, "/pulls", `{"title":"t"}`); code != http.StatusUnprocessableEntity {
		t.Errorf("POST pulls without head = %d, want 422", code)
	}

	s.SeedPull(Pull{Title: "old", Head: "aaaaaaaa_y", Base: "main", State: "closed"})
	for q, want := range map[string]int{
		"":                               1,
		"?state=open":                    1,
		"?state=closed":                  1,
		"?state=all":                     2,
		"?state=all&head=o:0f3c2a9e_x":   1,
		"?state=all&head=o:nope":         0,
		"?state=all&head=other:0f3c2a9e": 0,
		"?state=all&per_page=1":          1,
		"?state=all&per_page=1&page=2":   1,
		"?state=all&per_page=1&page=3":   0,
	} {
		code, got := call(t, s, http.MethodGet, "/pulls"+q, "")
		if code != http.StatusOK {
			t.Errorf("GET pulls%s = %d", q, code)
		}
		list(t, "pulls"+q, got, want)
	}

	code, got = call(t, s, http.MethodPost, "/issues/1/comments", `{"body":"hi"}`)
	if code != http.StatusCreated {
		t.Errorf("POST comment = %d, want 201", code)
	}
	commentID := int64(hasKeys(t, "comment", got, "id", "body")["id"].(float64))
	if code, _ := call(t, s, http.MethodPost, "/issues/9/comments", `{"body":"hi"}`); code != http.StatusNotFound {
		t.Errorf("POST comment on a missing pull = %d, want 404", code)
	}
	code, got = call(t, s, http.MethodGet, "/issues/1/comments", "")
	if code != http.StatusOK || len(list(t, "comments", got, 1)) != 1 {
		t.Errorf("GET comments = %d %v, want 200 with 1 item", code, got)
	}
	if code, _ := call(t, s, http.MethodGet, "/issues/9/comments", ""); code != http.StatusNotFound {
		t.Errorf("GET comments on missing pull = %d, want 404", code)
	}
	code, got = call(t, s, http.MethodPatch, "/issues/comments/"+strconv.FormatInt(commentID, 10), `{"body":"updated"}`)
	if code != http.StatusOK || hasKeys(t, "updated comment", got, "id", "body")["body"] != "updated" {
		t.Errorf("PATCH comment = %d %v, want 200 updated", code, got)
	}
	if code, _ := call(t, s, http.MethodPatch, "/issues/comments/999", `{"body":"nope"}`); code != http.StatusNotFound {
		t.Errorf("PATCH missing comment = %d, want 404", code)
	}
	if _, comments := s.Snapshot(); len(comments[1]) != 1 || comments[1][0] != "updated" {
		t.Errorf("comments = %v, want updated on pull 1", comments)
	}

	if code, got := call(t, s, http.MethodPatch, "/pulls/1", `{"base":"release"}`); code != http.StatusOK || hasKeys(t, "pull", got, "base")["base"].(map[string]any)["ref"] != "release" {
		t.Errorf("PATCH pull base = %d %v", code, got)
	}
	if code, got := call(t, s, http.MethodPatch, "/pulls/1", `{"title":"t2","body":"b2"}`); code != http.StatusOK || hasKeys(t, "pull", got, "title")["title"] != "t2" || hasKeys(t, "pull", got, "body")["body"] != "b2" || hasKeys(t, "pull", got, "base")["base"].(map[string]any)["ref"] != "release" {
		t.Errorf("PATCH pull title and body = %d %v", code, got)
	}
	if code, _ := call(t, s, http.MethodPatch, "/pulls/1", `{}`); code != http.StatusUnprocessableEntity {
		t.Errorf("PATCH with nothing to change = %d, want 422", code)
	}

	s.SetChecks([]CheckRun{{Name: "a", Status: "completed", Conclusion: "success"}, {Name: "b", Status: "queued"}})
	code, got = call(t, s, http.MethodGet, "/commits/abc/check-runs?filter=latest&per_page=1&page=2", "")
	runs := hasKeys(t, "check runs", got, "total_count", "check_runs")
	run := hasKeys(t, "check run", list(t, "check_runs", runs["check_runs"], 1)[0], "name", "status", "conclusion")
	if code != http.StatusOK || runs["total_count"] != 2.0 || run["name"] != "b" {
		t.Errorf("GET check-runs page 2 = %d %v", code, runs)
	}

	if code, _ := call(t, s, http.MethodGet, "/branches/main/protection", ""); code != http.StatusNotFound {
		t.Errorf("GET unprotected branch = %d, want 404", code)
	}
	s.Protect("release/1", 2)
	code, got = call(t, s, http.MethodGet, "/branches/release/1/protection", "")
	reviews := hasKeys(t, "protection", got, "required_pull_request_reviews")["required_pull_request_reviews"]
	if code != http.StatusOK || hasKeys(t, "reviews", reviews, "required_approving_review_count")["required_approving_review_count"] != 2.0 {
		t.Errorf("GET protection = %d %v", code, got)
	}

	for _, status := range []int{http.StatusMethodNotAllowed, http.StatusConflict, http.StatusUnprocessableEntity} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			s.FailMerge(status)
			code, got := call(t, s, http.MethodPut, "/pulls/1/merge", `{"merge_method":"merge"}`)
			if code != status || hasKeys(t, "merge error", got, "message", "documentation_url")["message"] != mergeErrors[status] {
				t.Errorf("PUT merge = %d %v, want %d", code, got, status)
			}
		})
	}
	if n, _ := s.Merges(); n != 0 {
		t.Errorf("merges = %d after failures, want 0", n)
	}
	s.AllowMerge()

	code, got = call(t, s, http.MethodPut, "/pulls/1/merge", `{"merge_method":"merge"}`)
	if m := hasKeys(t, "merge", got, "sha", "merged", "message"); code != http.StatusOK || m["merged"] != true {
		t.Errorf("PUT merge = %d %v", code, got)
	}
	if n, method := s.Merges(); n != 1 || method != "merge" {
		t.Errorf("merges = %d %q", n, method)
	}
	if code, _ := call(t, s, http.MethodPut, "/pulls/1/merge", `{"merge_method":"merge"}`); code != http.StatusMethodNotAllowed {
		t.Errorf("merging a merged pull = %d, want 405", code)
	}
	if code, _ := call(t, s, http.MethodPut, "/pulls/99/merge", `{}`); code != http.StatusNotFound {
		t.Errorf("merging a missing pull = %d, want 404", code)
	}
	if pulls, _ := s.Snapshot(); pulls[0].State != "closed" || !pulls[0].Merged {
		t.Errorf("merged pull = %+v, want closed and merged", pulls[0])
	}
	_, got = call(t, s, http.MethodGet, "/pulls?state=closed", "")
	closed := list(t, "closed pulls", got, 2)
	// Newest first: the seeded pull request 2, then the merged pull request 1.
	if m := hasKeys(t, "unmerged pull", closed[0], "merged_at"); m["merged_at"] != nil {
		t.Errorf("unmerged pull = %v, want merged_at null", m)
	}
	if m := hasKeys(t, "merged pull", closed[1], "merged_at"); m["merged_at"] == nil {
		t.Errorf("merged pull = %v, want merged_at set", m)
	}
}

func TestJobLogs(t *testing.T) {
	s := New(t, repo, token)
	s.SetLog(42, "step 1\nFAIL\n")
	get := func(id string) (int, string) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.URL+"/repos/"+repo+"/actions/jobs/"+id+"/logs", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(data)
	}
	if code, body := get("42"); code != http.StatusOK || body != "step 1\nFAIL\n" {
		t.Errorf("GET job 42 logs = %d %q, want the log", code, body)
	}
	if code, _ := get("43"); code != http.StatusNotFound {
		t.Errorf("GET job 43 logs = %d, want 404 for a job without a log", code)
	}
}

func TestRevokeToken(t *testing.T) {
	s := New(t, repo, token)
	revoke := func() int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, s.URL+"/installation/token", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	s.FailRevoke(http.StatusBadGateway)
	if got := revoke(); got != http.StatusBadGateway {
		t.Fatalf("failed revoke status = %d, want 502", got)
	}
	if s.Revoked() != 0 {
		t.Fatal("a failed revoke counted")
	}

	s.FailRevoke(0)
	if got := revoke(); got != http.StatusNoContent {
		t.Fatalf("revoke status = %d, want 204", got)
	}
	if s.Revoked() != 1 {
		t.Fatalf("Revoked = %d, want 1", s.Revoked())
	}
	calls := s.Calls()
	if len(calls) != 2 || calls[1] != "DELETE /installation/token" {
		t.Fatalf("calls = %v, want two revokes", calls)
	}
}

// TestAcceptedTokenExpires answers an accepted token until its expiry and
// 401 Bad credentials from then on, as GitHub treats an installation token.
func TestAcceptedTokenExpires(t *testing.T) {
	s := New(t, repo, token)
	now := time.Now()
	s.Accept("fresh", now.Add(time.Hour))
	s.Accept("expired", now)
	for _, tc := range []struct {
		token string
		want  int
	}{
		{token, http.StatusOK},
		{"fresh", http.StatusOK},
		{"expired", http.StatusUnauthorized},
	} {
		t.Run(tc.token, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.URL+"/repos/"+repo, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+tc.token)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Errorf("GET with %q = %d, want %d", tc.token, resp.StatusCode, tc.want)
			}
		})
	}
	if calls := s.Calls(); calls[len(calls)-1] != "401 GET /repos/"+repo {
		t.Errorf("calls = %q, want the expired call recorded as a 401", calls)
	}
}
