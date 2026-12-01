package main

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/api"
	"github.com/autobutler-org/factory/internal/db/dbtest"
	"github.com/autobutler-org/factory/internal/sandbox"
	"github.com/autobutler-org/factory/internal/work"
)

// claimedJSON is readyJSON once claimed locally.
var claimedJSON = strings.NewReplacer(`"state":"ready"`, `"state":"in_progress"`,
	`"claimed_by":null`, `"claimed_by":"7a1d0000-0000-4000-8000-00000000000a"`,
	`"lease_expires_at":null`, `"lease_expires_at":"2026-11-18T12:10:00Z"`).Replace(readyJSON)

const (
	sandboxesJSON = `{"sandboxes":[
{"name":"worker-old","key":"k","repo":"autobutler-org/quark","image":"i","phase":"failed","created":"2026-11-18T12:00:00Z"},
{"name":"worker-new","key":"k","repo":"autobutler-org/quark","image":"i","phase":"running","created":"2026-11-18T12:02:00Z"},
{"name":"worker-done","key":"k","repo":"autobutler-org/quark","image":"i","phase":"succeeded","created":"2026-11-18T12:03:00Z"}]}`
	logsJSON = `{"sandbox":{},"lines":[{"time":"2026-11-18T12:02:01Z","text":"claimed implement"},
{"time":"2026-11-18T12:02:02Z","text":"session running"}],"cursor":"c1","more":false,"pending":null}`
	pendingJSON = `{"sandbox":{},"lines":[],"cursor":"","more":false,
"pending":{"reason":"ImagePullBackOff","message":"pulling image"}}`
)

func TestLocalCommands(t *testing.T) {
	const id = "0b8c1f9e-0000-4000-8000-000000000002"
	const busy = "0b8c1f9e-0000-4000-8000-000000000001"
	routes := map[string]reply{
		"POST /api/v1/work/" + id + "/claim":                      ok(claimedJSON),
		"POST /api/v1/work/" + busy + "/claim":                    {http.StatusConflict, `{"error":{"code":"illegal_transition","message":"illegal transition","current_state":"in_progress","allowed":["in_review"]}}`},
		"POST /api/v1/work/done/claim":                            {http.StatusConflict, `{"error":{"code":"illegal_transition","message":"illegal transition","current_state":"completed","allowed":["design","ready"]}}`},
		"POST /api/v1/work/waits/claim":                           apiError(409, "unfinished_dependencies", "1 unfinished: item has unfinished dependencies"),
		"POST /api/v1/work/nope/claim":                            apiError(404, "not_found", "work item nope: not found"),
		"POST /api/v1/work/" + id + "/release":                    ok(readyJSON),
		"POST /api/v1/work/" + busy + "/release":                  apiError(409, "not_claimant", "caller does not hold the claim"),
		"POST /api/v1/work/expired/release":                       apiError(409, "lease_expired", "lease expired; stop working on it"),
		"POST /api/v1/work/" + id + "/steal":                      ok(claimedJSON),
		"POST /api/v1/work/" + busy + "/steal":                    apiError(403, "insufficient_scope", "POST /api/v1/work/x/steal needs the admin scope, which token:dev does not hold. Ask an admin for a token that does ('factory tokens create --scopes admin', or a role that includes it)"),
		"POST /api/v1/work/done/steal":                            apiError(409, "not_stealable", "work item done is completed; only an in_progress item can be stolen: item cannot be stolen"),
		"GET /api/v1/work/" + id:                                  ok(claimedJSON),
		"GET /api/v1/work/" + busy:                                ok(itemJSON),
		"GET /api/v1/work/nope":                                   apiError(404, "not_found", "work item nope: not found"),
		"GET /api/v1/work/" + busy + "/sandboxes":                 ok(sandboxesJSON),
		"GET /api/v1/work/" + id + "/sandboxes":                   ok(`{"sandboxes":[]}`),
		"GET /api/v1/work/pending/sandboxes":                      ok(`{"sandboxes":[{"name":"worker-p","key":"k","repo":"r","image":"i","phase":"pending","created":"2026-11-18T12:00:00Z"}]}`),
		"GET /api/v1/work/off/sandboxes":                          apiError(503, "sandboxes_not_configured", "the launcher is off, so this server runs no sandboxes; start factory serve with --launcher"),
		"GET /api/v1/work/" + busy + "/sandboxes/worker-new/logs": ok(logsJSON),
		"GET /api/v1/work/pending/sandboxes/worker-p/logs":        ok(pendingJSON),
	}
	cases := map[string][]string{
		"claim":                {"work", "claim", id},
		"claim_json":           {"work", "claim", "--output", "json", id},
		"claim_busy":           {"work", "claim", busy},
		"claim_done":           {"work", "claim", "done"},
		"claim_waits":          {"work", "claim", "waits"},
		"claim_not_found":      {"work", "claim", "nope"},
		"claim_no_id":          {"work", "claim"},
		"release":              {"work", "release", id, "--reason", "done for today"},
		"release_not_held":     {"work", "release", busy},
		"release_expired":      {"work", "release", "expired"},
		"steal":                {"work", "steal", id},
		"steal_not_admin":      {"work", "steal", busy},
		"steal_not_stealable":  {"work", "steal", "done"},
		"checkout":             {"work", "checkout", id},
		"checkout_json":        {"work", "checkout", "--output", "json", id},
		"checkout_not_claimed": {"work", "checkout", busy},
		"checkout_not_found":   {"work", "checkout", "nope"},
		"logs":                 {"work", "logs", busy},
		"logs_json":            {"work", "logs", "--output", "json", busy},
		"logs_no_sandbox":      {"work", "logs", id},
		"logs_pending":         {"work", "logs", "pending"},
		"logs_launcher_off":    {"work", "logs", "off"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			fakeServer(t, routes)
			golden(t, "local/"+name, transcript(t.Context(), args...))
		})
	}
	t.Run("not_signed_in", func(t *testing.T) {
		t.Setenv(apiTokenEnv, "")
		fakeServer(t, map[string]reply{"POST /api/v1/work/" + id + "/claim": apiError(401, "unauthorized", "send an API token")})
		golden(t, "local/not_signed_in", transcript(t.Context(), "work", "claim", id))
	})
}

// TestLogsFollow follows a log until interrupted, asking with the cursor of
// the read before.
func TestLogsFollow(t *testing.T) {
	const id = "0b8c1f9e-0000-4000-8000-000000000001"
	fakeServer(t, map[string]reply{
		"GET /api/v1/work/" + id + "/sandboxes":                          ok(sandboxesJSON),
		"GET /api/v1/work/" + id + "/sandboxes/worker-new/logs":          ok(logsJSON),
		"GET /api/v1/work/" + id + "/sandboxes/worker-new/logs?after=c1": ok(`{"lines":[{"time":"2026-11-18T12:02:03Z","text":"pushed"}],"cursor":"c2","more":false}`),
		"GET /api/v1/work/" + id + "/sandboxes/worker-new/logs?after=c2": ok(`{"lines":[],"cursor":"c2","more":false}`),
	})
	ctx, cancel := context.WithTimeout(t.Context(), logPoll*2+time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	if code := run(ctx, []string{"work", "logs", "-f", id}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	if want := "claimed implement\nsession running\npushed\n"; stdout.String() != want {
		t.Errorf("stdout = %q, want %q", stdout.String(), want)
	}
}

// TestLocalCommandsAgainstTheAPI claims, steals, checks out and releases
// through the real API, so the bodies the CLI sends are the server's.
func TestLocalCommandsAgainstTheAPI(t *testing.T) {
	pool := dbtest.NewDB(t)
	svc := work.New(pool)
	srv := httptest.NewServer(api.New(api.Config{Work: svc, Logger: slog.New(slog.DiscardHandler)}))
	t.Cleanup(srv.Close)
	t.Setenv(serverEnv, srv.URL)
	t.Setenv(apiTokenEnv, "")
	res, err := svc.Upsert(t.Context(), work.NewItem{Title: "Fix the importer", Repos: []string{"o/quark"}}, work.Actor{Kind: work.ActorUser, ID: "t"})
	if err != nil {
		t.Fatal(err)
	}
	id := res.Item.ID
	runCmd := func(want int, args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), args, &stdout, &stderr); code != want {
			t.Fatalf("%v: exit %d, want %d; stderr %q", args, code, want, stderr.String())
		}
		return stdout.String() + stderr.String()
	}
	if out := runCmd(1, "work", "checkout", id); !strings.Contains(out, "is not claimed locally (it is ready)") {
		t.Errorf("checkout before claiming = %q", out)
	}
	if out := runCmd(0, "work", "claim", id); !strings.Contains(out, "Claimed "+id) {
		t.Errorf("claim = %q", out)
	}
	if out := runCmd(1, "work", "claim", id); !strings.Contains(out, "is already being worked") {
		t.Errorf("claim again = %q", out)
	}
	if out := runCmd(1, "work", "steal", id); !strings.Contains(out, "local already holds it") {
		t.Errorf("steal from yourself = %q", out)
	}
	if out := runCmd(0, "work", "checkout", id); !strings.Contains(out, "git clone https://github.com/o/quark.git && cd quark") {
		t.Errorf("checkout = %q", out)
	}
	if out := runCmd(0, "work", "release", id, "--reason", "later"); out != "Released "+id+"; it is ready.\n" {
		t.Errorf("release = %q", out)
	}
	if out := runCmd(0, "work", "show", id); !strings.Contains(out, "released in_progress -> ready: later") {
		t.Errorf("show = %q", out)
	}
}

func TestExecCommand(t *testing.T) {
	routes := map[string]reply{
		"GET /api/v1/work/idle/exec":                      apiError(409, "no_sandbox", "work item idle is ready and no cluster worker holds a step of it now: no sandbox to exec into"),
		"GET /api/v1/work/two/exec":                       apiError(422, "invalid_request", "invalid input: work item two has 2 sandboxes (worker-a, worker-b); choose one"),
		"GET /api/v1/work/busy/exec?command=ls":           apiError(403, "insufficient_scope", "GET /api/v1/work/busy/exec needs the admin scope, which token:dev does not hold. Ask an admin for a token that does ('factory tokens create --scopes admin', or a role that includes it)"),
		"GET /api/v1/work/off/exec?command=ls&command=-l": apiError(503, "sandboxes_not_configured", "the launcher is off, so this server runs no sandboxes; start factory serve with --launcher"),
		"GET /api/v1/work/nope/exec":                      apiError(404, "not_found", "work item nope: not found"),
	}
	cases := map[string][]string{
		"exec_no_sandbox":   {"work", "exec", "idle"},
		"exec_two":          {"work", "exec", "two"},
		"exec_not_admin":    {"work", "exec", "busy", "--", "ls"},
		"exec_launcher_off": {"work", "exec", "off", "--", "ls", "-l"},
		"exec_not_found":    {"work", "exec", "nope"},
		"exec_no_id":        {"work", "exec", "--", "ls"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			fakeServer(t, routes)
			golden(t, "local/"+name, transcript(t.Context(), args...))
		})
	}
	t.Run("not_signed_in", func(t *testing.T) {
		t.Setenv(apiTokenEnv, "")
		fakeServer(t, map[string]reply{"GET /api/v1/work/idle/exec": apiError(401, "unauthorized", "send an API token")})
		golden(t, "local/exec_not_signed_in", transcript(t.Context(), "work", "exec", "idle"))
	})
}

// exitRuntime is the fake sandbox runtime, but "fail" exits 3.
type exitRuntime struct{ *sandbox.Fake }

type exitStatus int

func (e exitStatus) Error() string   { return "command terminated with non-zero exit code" }
func (e exitStatus) ExitStatus() int { return int(e) }

func (r exitRuntime) Exec(ctx context.Context, name string, req sandbox.ExecRequest) error {
	if req.Command[0] == "fail" {
		return exitStatus(3)
	}
	return r.Fake.Exec(ctx, name, req)
}

// TestExecAgainstTheAPI runs a command in a fake sandbox through the real
// API and its WebSocket.
func TestExecAgainstTheAPI(t *testing.T) {
	ctx := t.Context()
	svc := work.New(dbtest.NewDB(t))
	rt := sandbox.NewFake()
	srv := httptest.NewServer(api.New(api.Config{Work: svc, Logger: slog.New(slog.DiscardHandler), Sandboxes: exitRuntime{rt}}))
	t.Cleanup(srv.Close)
	t.Setenv(serverEnv, srv.URL)
	t.Setenv(apiTokenEnv, "")
	res, err := svc.Upsert(ctx, work.NewItem{Title: "t", Repos: []string{"o/a"}}, work.Actor{Kind: work.ActorUser, ID: "t"})
	if err != nil {
		t.Fatal(err)
	}
	id := res.Item.ID
	w, err := svc.RegisterWorker(ctx, work.WorkerInput{Name: "worker-abc", Kind: work.WorkerCluster})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := svc.ClaimStep(ctx, w.ID, ""); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if _, err := rt.Ensure(ctx, "worker-abc", id+"/o/a", ""); err != nil {
		t.Fatal(err)
	}
	rt.SetPhase("worker-abc", sandbox.PhaseRunning)

	var stdout, stderr bytes.Buffer
	if code := run(ctx, []string{"work", "exec", id, "--", "ls", "-la"}, &stdout, &stderr); code != 0 || stdout.String() != "worker-abc: ls -la\n" {
		t.Fatalf("exec: exit %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
	}
	if code := run(ctx, []string{"work", "exec", id, "--", "fail"}, &stdout, &stderr); code != 3 {
		t.Fatalf("failing command: exit %d, want 3; stderr %q", code, stderr.String())
	}
	stdout.Reset()
	if code := run(ctx, []string{"work", "show", id}, &stdout, &stderr); code != 0 ||
		strings.Count(stdout.String(), "exec_started") != 2 || strings.Count(stdout.String(), "exec_ended") != 2 {
		t.Errorf("show = %q, want the sessions on the timeline", stdout.String())
	}
}
