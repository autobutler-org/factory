package main

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/codehost/fakegh"
)

const repo = "dev/hello"

func gitCmd(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func start(t *testing.T, root string) (*fakegh.Server, string) {
	t.Helper()
	s := fakegh.Handler(repo, t.Errorf)
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	if err := seed(t.Context(), s, gitBin, root, repo); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(handler(s, gitBin, root, repo))
	t.Cleanup(srv.Close)
	return s, srv.URL
}

func TestServesTheSeededRepositoryOverHTTP(t *testing.T) {
	root := t.TempDir()
	s, url := start(t, root)
	s.Accept("tok", time.Time{})
	authed := strings.Replace(url, "http://", "http://x-access-token:tok@", 1) + "/git/" + repo + ".git"

	clone := filepath.Join(t.TempDir(), "c")
	if out, err := gitCmd(t, ".", "clone", "-q", authed, clone); err != nil {
		t.Fatalf("clone: %v: %s", err, out)
	}
	got, err := os.ReadFile(filepath.Join(clone, ".factory", "config.toml"))
	if err != nil || string(got) != seedFiles[".factory/config.toml"] {
		t.Fatalf("cloned config = %q, %v", got, err)
	}

	// A worker pushes a branch.
	if err := os.WriteFile(filepath.Join(clone, "hello.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"checkout", "-q", "-b", "topic"}, {"add", "-A"}, {"commit", "-q", "-m", "hello"}, {"push", "-q", "origin", "topic"}} {
		if out, err := gitCmd(t, clone, args...); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	if out, err := gitCmd(t, ".", "--git-dir", filepath.Join(root, repo+".git"), "show", "topic:hello.txt"); err != nil || out != "hello\n" {
		t.Errorf("pushed hello.txt = %q, %v", out, err)
	}

	// The contents API serves main's config, as the server reads it to plan.
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url+"/repos/"+repo+"/contents/.factory/config.toml", nil)
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("contents = %s, want 200", resp.Status)
	}
}

func TestRefusesGitWithoutAnAcceptedToken(t *testing.T) {
	_, url := start(t, t.TempDir())
	for name, u := range map[string]string{
		"no token":    url + "/git/" + repo + ".git",
		"wrong token": strings.Replace(url, "http://", "http://x-access-token:nope@", 1) + "/git/" + repo + ".git",
	} {
		t.Run(name, func(t *testing.T) {
			if out, err := gitCmd(t, ".", "clone", "-q", u, filepath.Join(t.TempDir(), "c")); err == nil {
				t.Fatalf("clone succeeded: %s", out)
			}
		})
	}
	resp, err := http.Get(url + "/git/other/repo.git/info/refs?service=git-upload-pack") //nolint:noctx // test only
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("another repository = %s, want 404", resp.Status)
	}
}

func TestSeedKeepsAnExistingRepository(t *testing.T) {
	root := t.TempDir()
	start(t, root)
	bare := filepath.Join(root, repo+".git")
	before, err := gitCmd(t, ".", "--git-dir", bare, "rev-parse", "main")
	if err != nil {
		t.Fatal(before)
	}
	start(t, root)
	after, _ := gitCmd(t, ".", "--git-dir", bare, "rev-parse", "main")
	if before != after {
		t.Errorf("main moved from %s to %s on a second start", before, after)
	}
}

// TestRunWithARelativeRoot starts the command as make dev/serve does, with a
// relative --root, and clones from it.
func TestRunWithARelativeRoot(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	t.Chdir(t.TempDir())
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan int, 1)
	var stderr bytes.Buffer
	go func() { done <- run(ctx, []string{"--addr", addr, "--root", "build/git", "--token", "tok"}, &stderr) }()
	url := "http://x-access-token:tok@" + addr + "/git/" + repo + ".git"
	deadline := time.Now().Add(30 * time.Second)
	for {
		out, err := gitCmd(t, ".", "clone", "-q", url, "c")
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("clone: %v: %s\nfakegh: %s", err, out, stderr.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
	cancel()
	if code := <-done; code != 0 {
		t.Errorf("run = %d, want 0 after a shutdown: %s", code, stderr.String())
	}
}

func TestUsage(t *testing.T) {
	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"--help"}, 0, "Usage: fakegh"},
		{[]string{"--repo", "nope"}, 2, "not owner/name"},
		{[]string{"--bogus"}, 2, "flag provided but not defined"},
	} {
		var stderr bytes.Buffer
		if code := run(t.Context(), tc.args, &stderr); code != tc.code || !strings.Contains(stderr.String(), tc.want) {
			t.Errorf("run(%v) = %d, %q; want %d with %q", tc.args, code, stderr.String(), tc.code, tc.want)
		}
	}
}
