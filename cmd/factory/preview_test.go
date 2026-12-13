package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestFormatRemaining(t *testing.T) {
	tests := []struct {
		d    time.Duration
		want string
	}{
		{-5 * time.Second, "expired"},
		{0, "expired"},
		{30 * time.Second, "<1m"},
		{15 * time.Minute, "15m"},
		{2 * time.Hour, "2h"},
		{2*time.Hour + 35*time.Minute, "2h35m"},
	}
	for _, tt := range tests {
		if got := formatRemaining(tt.d); got != tt.want {
			t.Errorf("formatRemaining(%v) = %q, want %q", tt.d, got, tt.want)
		}
	}
}

func TestWorkPreviewCommand(t *testing.T) {
	const id = "0b8c1f9e-0000-4000-8000-000000000001"
	expires := time.Now().UTC().Add(3*time.Hour + 15*time.Minute).Format(time.RFC3339)
	previewsJSON := `{"previews":[{"id":"p1","work_item_id":"` + id + `","step_id":"s1","repo":"autobutler-org/web","branch":"feat/preview","commit_sha":"deadbeef123456","pod_name":"worker-prev1-pod","port":3000,"url":"https://worker-prev1-pod.preview.factory.test","state":"ready","stop_reason":"","created_at":"2026-11-18T12:00:00Z","ready_at":"2026-11-18T12:01:00Z","expires_at":"` + expires + `","stopped_at":null,"first_opened_by":"","first_opened_at":null}]}`
	startStepJSON := `{"step":{"id":"s1","graph_id":"g1","position":5,"key":"autobutler-org/web/preview","kind":"preview","params":{"repo":"autobutler-org/web","port":3000},"sandbox_key":"` + id + `/autobutler-org/web/preview","condition":"","state":"ready","attempts":0,"claimed_by":null,"lease_expires_at":null,"stage":"","stage_reported_at":null,"available_at":"2026-11-18T12:05:00Z","result":null,"started_at":null,"finished_at":null}}`
	stoppedJSON := `{"stopped":[{"id":"p1","work_item_id":"` + id + `","step_id":"s1","repo":"autobutler-org/web","branch":"feat/preview","commit_sha":"deadbeef123456","pod_name":"worker-prev1-pod","port":3000,"url":"https://worker-prev1-pod.preview.factory.test","state":"stopped","stop_reason":"stopped","created_at":"2026-11-18T12:00:00Z","ready_at":"2026-11-18T12:01:00Z","expires_at":"` + expires + `","stopped_at":"2026-11-18T12:05:00Z","first_opened_by":"","first_opened_at":null}]}`

	routes := map[string]reply{
		"GET /api/v1/work/" + id + "/previews":                                 ok(previewsJSON),
		"GET /api/v1/work/0b8c1f9e-0000-4000-8000-000000000002/previews":       ok(`{"previews":[]}`),
		"POST /api/v1/work/" + id + "/previews/start":                          ok(startStepJSON),
		"POST /api/v1/work/" + id + "/previews/stop":                           ok(stoppedJSON),
		"POST /api/v1/work/0b8c1f9e-0000-4000-8000-000000000002/previews/stop": ok(`{"stopped":[]}`),
	}

	t.Run("list table", func(t *testing.T) {
		fakeServer(t, routes)
		var out, errBuf bytes.Buffer
		code := run(t.Context(), []string{"work", "preview", id}, &out, &errBuf)
		if code != 0 {
			t.Fatalf("exit %d, stderr: %s", code, errBuf.String())
		}
		got := out.String()
		for _, want := range []string{"REPO", "STATE", "URL", "REMAINING", "COMMIT", "autobutler-org/web", "ready", "https://worker-prev1-pod.preview.factory.test", "deadbee"} {
			if !strings.Contains(got, want) {
				t.Errorf("output missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("list empty", func(t *testing.T) {
		fakeServer(t, routes)
		var out, errBuf bytes.Buffer
		code := run(t.Context(), []string{"work", "preview", "0b8c1f9e-0000-4000-8000-000000000002"}, &out, &errBuf)
		if code != 0 || !strings.Contains(out.String(), "No previews") {
			t.Fatalf("code=%d out=%q err=%q", code, out.String(), errBuf.String())
		}
	})

	t.Run("list json flag", func(t *testing.T) {
		fakeServer(t, routes)
		var out, errBuf bytes.Buffer
		code := run(t.Context(), []string{"work", "preview", "--json", id}, &out, &errBuf)
		if code != 0 {
			t.Fatalf("exit %d, stderr: %s", code, errBuf.String())
		}
		var body struct {
			Previews []map[string]any `json:"previews"`
		}
		if err := json.Unmarshal(out.Bytes(), &body); err != nil || len(body.Previews) != 1 {
			t.Fatalf("json = %q, err=%v", out.String(), err)
		}
	})

	t.Run("start", func(t *testing.T) {
		fakeServer(t, routes)
		var out, errBuf bytes.Buffer
		code := run(t.Context(), []string{"work", "preview", id, "start", "--repo", "autobutler-org/web"}, &out, &errBuf)
		if code != 0 || !strings.Contains(out.String(), "Preview starting for autobutler-org/web/preview") {
			t.Fatalf("code=%d out=%q err=%q", code, out.String(), errBuf.String())
		}
	})

	t.Run("stop", func(t *testing.T) {
		fakeServer(t, routes)
		var out, errBuf bytes.Buffer
		code := run(t.Context(), []string{"work", "preview", id, "stop", "--repo", "autobutler-org/web"}, &out, &errBuf)
		if code != 0 || !strings.Contains(out.String(), "Stopped preview for autobutler-org/web") {
			t.Fatalf("code=%d out=%q err=%q", code, out.String(), errBuf.String())
		}
	})

	t.Run("stop none active", func(t *testing.T) {
		fakeServer(t, routes)
		var out, errBuf bytes.Buffer
		code := run(t.Context(), []string{"work", "preview", "0b8c1f9e-0000-4000-8000-000000000002", "stop"}, &out, &errBuf)
		if code != 0 || !strings.Contains(out.String(), "No active previews") {
			t.Fatalf("code=%d out=%q err=%q", code, out.String(), errBuf.String())
		}
	})

	t.Run("bad action", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := run(t.Context(), []string{"work", "preview", id, "restart"}, &out, &errBuf)
		if code != 2 || !strings.Contains(errBuf.String(), "unknown action") {
			t.Fatalf("code=%d err=%q, want 2 with unknown action", code, errBuf.String())
		}
	})
}
