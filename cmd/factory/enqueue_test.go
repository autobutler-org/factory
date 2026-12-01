package main

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/autobutler-org/factory/internal/adapters"
	"github.com/autobutler-org/factory/internal/adapters/github"
	"github.com/autobutler-org/factory/internal/api"
	"github.com/autobutler-org/factory/internal/codehost/fakegh"
	"github.com/autobutler-org/factory/internal/db/dbtest"
	"github.com/autobutler-org/factory/internal/work"
)

func TestWriteCommands(t *testing.T) {
	const id = "0b8c1f9e-0000-4000-8000-000000000002"
	routes := map[string]reply{
		"POST /api/v1/work":                        {http.StatusCreated, `{"item":` + readyJSON + `,"created":true,"changed":true,"reason":""}`},
		"POST /api/v1/work/" + id + "/transitions": ok(strings.Replace(readyJSON, `"state":"ready"`, `"state":"design"`, 1)),
		"POST /api/v1/work/done/transitions":       {http.StatusConflict, `{"error":{"code":"illegal_transition","message":"illegal transition","current_state":"design","allowed":["ready","blocked","wont_fix"]}}`},
		"POST /api/v1/work/waits/transitions":      apiError(409, "unfinished_dependencies", "an item it is blocked by is unfinished"),
		"POST /api/v1/work/nope/transitions":       apiError(404, "not_found", "work item not found"),
		"POST /api/v1/work:batch": ok(`{"results":[{"index":0,"status":201,"item":` + readyJSON + `,"created":true,"changed":true},` +
			`{"index":1,"status":422,"error":{"code":"invalid_request","message":"invalid input: title is required"}}]}`),
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "item.json")
	if err := os.WriteFile(file, []byte(`{"title": "rotate the staging certificates"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	notJSON := filepath.Join(dir, "item.txt")
	if err := os.WriteFile(notJSON, []byte("title: x"), 0o600); err != nil {
		t.Fatal(err)
	}
	items := filepath.Join(dir, "items.jsonl")
	if err := os.WriteFile(items, []byte("{\"title\": \"rotate the staging certificates\"}\n\n{\"body\": \"no title\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	badLine := filepath.Join(dir, "bad.jsonl")
	if err := os.WriteFile(badLine, []byte("{\"title\": \"one\"}\ntitle: two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty.jsonl")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := map[string][]string{
		"enqueue_ref":                 {"work", "enqueue", "https://github.com/autobutler-org/quark/issues/123", "--state", "design"},
		"enqueue_ref_and_title":       {"work", "enqueue", "https://github.com/autobutler-org/quark/issues/123", "--title", "x", "--repos", "o/r"},
		"enqueue_two_refs":            {"work", "enqueue", "https://github.com/o/r/issues/1", "https://github.com/o/r/issues/2"},
		"enqueue_from_file":           {"work", "enqueue", "--from-file", items},
		"enqueue_from_file_json":      {"work", "enqueue", "--from-file", items, "--output", "json"},
		"enqueue_from_file_and_flags": {"work", "enqueue", "--from-file", items, "--file", file},
		"enqueue_from_file_bad_line":  {"work", "enqueue", "--from-file", badLine},
		"enqueue_from_file_empty":     {"work", "enqueue", "--from-file", empty},
		"enqueue":                     {"work", "enqueue", "--title", "rotate the staging certificates", "--repos", "autobutler-org/infra"},
		"enqueue_json":                {"work", "enqueue", "--title", "rotate the staging certificates", "--output", "json"},
		"enqueue_file":                {"work", "enqueue", "--file", file},
		"enqueue_no_title":            {"work", "enqueue"},
		"enqueue_bad_state":           {"work", "enqueue", "--title", "x", "--state", "completed"},
		"enqueue_file_and_flags":      {"work", "enqueue", "--file", file, "--title", "x"},
		"enqueue_missing_file":        {"work", "enqueue", "--file", "/nonexistent/item.json"},
		"enqueue_not_json":            {"work", "enqueue", "--file", notJSON},
		"move":                        {"work", "move", id, "design", "--reason", "needs a design"},
		"move_json":                   {"work", "move", "--output", "json", id, "design"},
		"move_refused":                {"work", "move", "done", "completed"},
		"move_blocked":                {"work", "move", "waits", "in_progress"},
		"move_not_found":              {"work", "move", "nope", "ready"},
		"move_bad_state":              {"work", "move", id, "sideways"},
		"move_no_state":               {"work", "move", id},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			fakeServer(t, routes)
			out := transcript(t.Context(), args...)
			golden(t, "write/"+name, strings.ReplaceAll(out, dir, "$TMP"))
		})
	}
}

// TestWriteCommandsAgainstTheAPI runs enqueue and move against the real API,
// so the bodies the CLI sends and the refusals it reads are the server's.
func TestWriteCommandsAgainstTheAPI(t *testing.T) {
	pool := dbtest.NewDB(t)
	srv := httptest.NewServer(api.New(api.Config{Work: work.New(pool), Logger: slog.New(slog.DiscardHandler)}))
	t.Cleanup(srv.Close)
	t.Setenv(serverEnv, srv.URL)
	t.Setenv(apiTokenEnv, "")
	runOK := func(args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), args, &stdout, &stderr); code != 0 {
			t.Fatalf("%v: exit %d, stderr %q", args, code, stderr.String())
		}
		return stdout.String()
	}
	out := runOK("work", "enqueue", "--title", "an idea", "--state", "design", "--repos", "o/r", "--requires", "claude", "--idempotency-key", "k", "--output", "json")
	var id string
	if _, after, found := strings.Cut(out, `"id": "`); found {
		id, _, _ = strings.Cut(after, `"`)
	}
	if id == "" {
		t.Fatalf("enqueue printed no id: %s", out)
	}
	if again := runOK("work", "enqueue", "--title", "an idea", "--idempotency-key", "k"); !strings.Contains(again, "Already enqueued "+id) {
		t.Errorf("repeat with the same key = %q, want the first item", again)
	}
	items := filepath.Join(t.TempDir(), "items.jsonl")
	if err := os.WriteFile(items, []byte(`{"title": "first", "source": "cron", "external_id": "c1"}`+"\n"+`{"title": ""}`+"\n"+`{"title": "third", "state": "design"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"work", "enqueue", "--from-file", items}, &stdout, &stderr); code != 1 ||
		strings.Count(stdout.String(), "enqueued ") != 2 || !strings.Contains(stderr.String(), "line 2: ") {
		t.Errorf("--from-file: exit %d, stdout %q, stderr %q; want two enqueued and line 2 refused", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"work", "move", id, "completed"}, &stdout, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), "From design it may move to: ready, blocked, wont_fix.") {
		t.Errorf("illegal move: exit %d, stderr %q; want the allowed targets", code, stderr.String())
	}
	if moved := runOK("work", "move", id, "ready", "--reason", "designed"); moved != "Moved "+id+" to ready.\n" {
		t.Errorf("move = %q", moved)
	}
	if shown := runOK("work", "show", id); !strings.Contains(shown, "transition design -> ready: designed") {
		t.Errorf("show = %q, want the move on the timeline", shown)
	}
}

// TestEnqueueByReferenceAgainstTheAPI enqueues a GitHub issue by its URL
// against the real API, which reads it from fakegh.
func TestEnqueueByReferenceAgainstTheAPI(t *testing.T) {
	gh := fakegh.New(t, "autobutler-org/quark", "ghs_issues")
	gh.SeedIssue(fakegh.Issue{Number: 123, Title: "add null check to the importer", Body: "it panics on empty rows"})
	resolver := github.New(github.Config{API: gh.URL, Token: func(context.Context, string) (string, error) { return "ghs_issues", nil }})
	srv := httptest.NewServer(api.New(api.Config{
		Work: work.New(dbtest.NewDB(t)), Logger: slog.New(slog.DiscardHandler), Resolvers: []adapters.Resolver{resolver},
	}))
	t.Cleanup(srv.Close)
	t.Setenv(serverEnv, srv.URL)
	t.Setenv(apiTokenEnv, "")
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"work", "enqueue", "https://github.com/autobutler-org/quark/issues/123", "--state", "design"}, &stdout, &stderr); code != 0 ||
		!strings.Contains(stdout.String(), ": add null check to the importer (design)") {
		t.Errorf("by reference: exit %d, stdout %q, stderr %q; want the issue enqueued in design", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"work", "enqueue", "https://jira.example.com/browse/ABC-1"}, &stdout, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), "https://github.com/OWNER/REPO/issues/NUMBER") {
		t.Errorf("unknown reference: exit %d, stderr %q; want the accepted forms", code, stderr.String())
	}
}
