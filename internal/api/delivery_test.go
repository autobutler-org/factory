package api_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

type deploymentAnswer struct {
	Deployment *struct {
		ID         int64  `json:"id"`
		Source     string `json:"source"`
		ExternalID string `json:"external_id"`
		Status     string `json:"status"`
	} `json:"deployment"`
	Changed bool   `json:"changed"`
	Reason  string `json:"reason"`
}

type failureAnswer struct {
	ChangeFailure struct {
		ID           int64  `json:"id"`
		DeploymentID *int64 `json:"deployment_id"`
		Source       string `json:"source"`
		ExternalID   string `json:"external_id"`
	} `json:"change_failure"`
	Created bool `json:"created"`
}

func TestRecordDeployment(t *testing.T) {
	c, pool := newEnqueueServer(t, "o")
	const body = `{"repo":"o/app","environment":"production","status":"success","sha":"abc","finished_at":"2026-11-02T10:00:00Z","external_id":"run-1"}`

	var got deploymentAnswer
	if resp := c.do(http.MethodPost, "/api/v1/deployments", body, &got); resp.StatusCode != http.StatusOK || !got.Changed ||
		got.Deployment == nil || got.Deployment.Source != "api" || got.Deployment.ExternalID != "run-1" {
		t.Fatalf("POST = %d %+v, want the deployment stored under source api", resp.StatusCode, got)
	}
	got = deploymentAnswer{}
	if resp := c.do(http.MethodPost, "/api/v1/deployments", body, &got); resp.StatusCode != http.StatusOK || got.Changed || got.Reason == "" {
		t.Errorf("the same deployment again = %d %+v, want no change and a reason", resp.StatusCode, got)
	}
	got = deploymentAnswer{}
	staging := strings.Replace(strings.Replace(body, "production", "staging", 1), "run-1", "run-2", 1)
	if resp := c.do(http.MethodPost, "/api/v1/deployments", staging, &got); resp.StatusCode != http.StatusOK || got.Changed ||
		got.Deployment != nil || !strings.Contains(got.Reason, "not production") {
		t.Errorf("staging = %d %+v, want it not stored, with a reason", resp.StatusCode, got)
	}
	got = deploymentAnswer{}
	keyed := `{"repo":"o/app","environment":"production","status":"failure","source":"argo"}`
	if resp := c.do(http.MethodPost, "/api/v1/deployments", keyed, &got, "Idempotency-Key", "k-1"); resp.StatusCode != http.StatusOK ||
		got.Deployment == nil || got.Deployment.ExternalID != "k-1" || got.Deployment.Source != "argo" {
		t.Errorf("keyed = %d %+v, want external_id from the Idempotency-Key", resp.StatusCode, got)
	}

	for name, tc := range map[string]struct {
		body   string
		status int
		code   string
	}{
		"no external id or key": {`{"repo":"o/app","environment":"production","status":"success"}`, http.StatusUnprocessableEntity, "invalid_request"},
		"another owner":         {`{"repo":"x/app","environment":"production","status":"success","external_id":"1"}`, http.StatusUnprocessableEntity, "invalid_request"},
		"unknown status":        {`{"repo":"o/app","environment":"production","status":"pending","external_id":"1"}`, http.StatusUnprocessableEntity, "invalid_request"},
		"unknown field":         {`{"repo":"o/app","env":"production"}`, http.StatusBadRequest, "malformed_request"},
	} {
		t.Run(name, func(t *testing.T) {
			var e apiError
			if resp := c.do(http.MethodPost, "/api/v1/deployments", tc.body, &e); resp.StatusCode != tc.status || e.Error.Code != tc.code {
				t.Errorf("POST %s = %d %s, want %d %s", tc.body, resp.StatusCode, e.Error.Code, tc.status, tc.code)
			}
		})
	}

	rows := inbound(t, pool)
	if len(rows) != 8 || !strings.HasPrefix(rows[0].ID, "deployment-") || rows[0].Result != "applied" || rows[1].Result != "ignored" || rows[4].Result != "rejected" {
		t.Errorf("inbound rows = %+v, want each call recorded", rows)
	}
	if resp := c.as("", http.MethodPost, "/api/v1/deployments", body, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("without the token = %d, want 401", resp.StatusCode)
	}
}

func TestRecordChangeFailure(t *testing.T) {
	c, pool := newEnqueueServer(t)
	var d deploymentAnswer
	c.do(http.MethodPost, "/api/v1/deployments", `{"repo":"o/app","environment":"production","status":"success","finished_at":"2026-11-02T10:00:00Z","external_id":"run-1"}`, &d)
	if d.Deployment == nil {
		t.Fatal("no deployment")
	}

	const body = `{"repo":"o/app","detected_at":"2026-11-02T11:00:00Z","source":"pager","external_id":"INC-1","note":"checkout down"}`
	var got failureAnswer
	if resp := c.do(http.MethodPost, "/api/v1/change-failures", body, &got); resp.StatusCode != http.StatusCreated || !got.Created ||
		got.ChangeFailure.DeploymentID == nil || *got.ChangeFailure.DeploymentID != d.Deployment.ID {
		t.Fatalf("POST = %d %+v, want 201 blaming the live deployment %d", resp.StatusCode, got, d.Deployment.ID)
	}
	first := got.ChangeFailure.ID
	got = failureAnswer{}
	if resp := c.do(http.MethodPost, "/api/v1/change-failures", body, &got); resp.StatusCode != http.StatusOK || got.Created || got.ChangeFailure.ID != first {
		t.Errorf("the same failure again = %d %+v, want 200 with the first", resp.StatusCode, got)
	}
	var e apiError
	unknown := fmt.Sprintf(`{"repo":"o/app","deployment_id":%d,"external_id":"INC-2"}`, d.Deployment.ID+100)
	if resp := c.do(http.MethodPost, "/api/v1/change-failures", unknown, &e); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("an unknown deployment = %d %+v, want 422", resp.StatusCode, e)
	}

	// A recorded call replays.
	rows := inbound(t, pool)
	var out struct{ Result, Reason string }
	if resp := c.do(http.MethodPost, "/api/v1/adapters/api/deliveries/"+rows[1].ID+"/replay", "", &out); resp.StatusCode != http.StatusOK ||
		!strings.HasPrefix(rows[1].ID, "failure-") || out.Result != "ignored" || !strings.Contains(out.Reason, "already recorded") {
		t.Errorf("replay %s = %d %+v, want ignored as already recorded", rows[1].ID, resp.StatusCode, out)
	}
	if resp := c.do(http.MethodPost, "/api/v1/adapters/api/deliveries/"+rows[0].ID+"/replay", "", &out); resp.StatusCode != http.StatusOK || out.Result != "ignored" {
		t.Errorf("replay %s = %d %+v, want ignored", rows[0].ID, resp.StatusCode, out)
	}
}

func TestEnqueueAFix(t *testing.T) {
	c, _ := newEnqueueServer(t)
	broken := c.enqueue(`{"title":"feature","repos":["o/app"]}`)
	var out struct {
		ID int64 `json:"id"`
	}
	if resp := c.do(http.MethodPost, "/api/v1/work/"+broken.Item.ID+"/outputs",
		`{"repo":"o/app","kind":"commit","sha":"abc","first_commit_at":"2026-11-02T09:00:00Z"}`, &out); resp.StatusCode != http.StatusOK {
		t.Fatalf("record output = %d", resp.StatusCode)
	}
	var fix struct {
		Item struct {
			Kind          string `json:"kind"`
			FixesOutputID *int64 `json:"fixes_output_id"`
		} `json:"item"`
	}
	body := fmt.Sprintf(`{"title":"fix it","repos":["o/app"],"kind":"fix","fixes_output_id":%d}`, out.ID)
	if resp := c.do(http.MethodPost, "/api/v1/work", body, &fix); resp.StatusCode != http.StatusCreated || fix.Item.Kind != "fix" ||
		fix.Item.FixesOutputID == nil || *fix.Item.FixesOutputID != out.ID {
		t.Errorf("enqueue a fix = %d %+v", resp.StatusCode, fix)
	}
	var e apiError
	if resp := c.do(http.MethodPost, "/api/v1/work", `{"title":"t","kind":"feature","fixes_output_id":1}`, &e); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("fixes_output_id on a feature = %d, want 422", resp.StatusCode)
	}
}
