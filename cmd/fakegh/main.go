// Command fakegh is the development code host: the fake GitHub API of
// internal/codehost/fakegh for one repository, a GitHub App that mints
// installation tokens for it, and the repository itself over git's smart
// HTTP protocol at /git/<owner>/<name>.git. It seeds the repository on first
// start with a .factory/config.toml whose gate the fake agent's change passes.
// Pull requests and tokens are kept in memory and are lost when it stops; the
// repository is kept in --root.
//
// It is for the development loops in docs/development.md, on a laptop and in a
// kind cluster. It ships only in the development image (Dockerfile.dev),
// never in a released one, and never talks to GitHub.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/autobutler-org/factory/internal/codehost"
	"github.com/autobutler-org/factory/internal/codehost/fakegh"
)

// seedFiles are the repository's files on main after the first start.
var seedFiles = map[string]string{
	"README.md": "# hello\n\nThe development repository fakegh seeds (docs/development.md).\n",
	// The fake agent writes hello.txt (cmd/fakeagent/claude).
	".factory/config.toml": "# How the factory works on this repository.\ngate = \"test -f hello.txt\"\n",
}

// gitTimeout bounds each git command that seeds the repository.
const gitTimeout = time.Minute

func main() {
	os.Exit(runWithSignals())
}

// runWithSignals runs until SIGINT or SIGTERM.
func runWithSignals() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return run(ctx, os.Args[1:], os.Stderr)
}

func run(ctx context.Context, args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("fakegh", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addr := fs.String("addr", "127.0.0.1:8081", "listen `address`")
	repo := fs.String("repo", "dev/hello", "the one repository, `owner/name`")
	root := fs.String("root", filepath.Join(os.TempDir(), "fakegh"), "`directory` that holds the bare repository")
	appKeyFile := fs.String("app-key-file", "", "the GitHub App's PEM private key `file`, the one factory serve signs with; empty mints no tokens")
	token := fs.String("token", "", "a `token` accepted besides minted ones, to read the fake with curl")
	fs.Usage = func() {
		fmt.Fprint(stderr, "Usage: fakegh [flags]\n\nServe a fake GitHub API and git over HTTP for one repository, for development.\n\nFlags:\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if owner, name, ok := strings.Cut(*repo, "/"); !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		fmt.Fprintf(stderr, "fakegh: --repo %q is not owner/name, for example dev/hello\n", *repo)
		return 2
	}
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	gitBin, err := exec.LookPath("git")
	if err != nil {
		fmt.Fprintln(stderr, "fakegh: git is not on PATH. Install git, then start fakegh again.")
		return 1
	}
	s := fakegh.Handler(*repo, func(format string, args ...any) { log.Warn(fmt.Sprintf(format, args...)) })
	if *token != "" {
		s.Accept(*token, time.Time{})
	}
	if *appKeyFile != "" {
		pemBytes, err := os.ReadFile(*appKeyFile)
		if err != nil {
			fmt.Fprintf(stderr, "fakegh: read --app-key-file: %v. Point it at the PEM key factory serve uses.\n", err)
			return 1
		}
		key, err := codehost.ParsePrivateKey(pemBytes)
		if err != nil {
			fmt.Fprintf(stderr, "fakegh: --app-key-file %s: %v\n", *appKeyFile, err)
			return 1
		}
		s.TrustApp(&key.PublicKey)
	}
	// git runs the seed from a scratch directory and http-backend from its
	// own, so the root must not be relative.
	if *root, err = filepath.Abs(*root); err != nil {
		fmt.Fprintf(stderr, "fakegh: --root: %v\n", err)
		return 1
	}
	if err := seed(ctx, s, gitBin, *root, *repo); err != nil {
		fmt.Fprintf(stderr, "fakegh: seed %s in %s: %v\n", *repo, *root, err)
		return 1
	}
	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		fmt.Fprintf(stderr, "fakegh: listen on %s: %v. Pick a free address with --addr.\n", *addr, err)
		return 1
	}
	srv := &http.Server{
		Handler:           handler(s, gitBin, *root, *repo),
		ReadHeaderTimeout: 10 * time.Second,
		// These also bound git http-backend, which net/http/cgi starts
		// without a context: it exits when the request's pipes close.
		ReadTimeout:  5 * time.Minute,
		WriteTimeout: 5 * time.Minute,
	}
	log.Info("serving", "addr", listener.Addr().String(), "repo", *repo, "git", "/git/"+*repo+".git")
	served := make(chan error, 1)
	go func() { served <- srv.Serve(listener) }()
	select {
	case err := <-served:
		log.Error("server stopped", "err", err)
		return 1
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdown)
	return 0
}

// handler serves git at /git/ and the API everywhere else.
func handler(s *fakegh.Server, gitBin, root, repo string) http.Handler {
	backend := &cgi.Handler{
		Path: gitBin, Args: []string{"http-backend"}, Root: "/git",
		Env:        []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1"},
		InheritEnv: []string{"PATH"},
	}
	mux := http.NewServeMux()
	mux.Handle("/", s)
	mux.HandleFunc("/git/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/git/"+repo+".git/") {
			http.NotFound(w, r)
			return
		}
		// git sends the installation token as GitHub takes it: Basic
		// x-access-token:<token>.
		if _, password, ok := r.BasicAuth(); !ok || !s.Accepts(password) {
			w.Header().Set("WWW-Authenticate", `Basic realm="fakegh"`)
			http.Error(w, "Bad credentials", http.StatusUnauthorized)
			return
		}
		backend.ServeHTTP(w, r)
	})
	return mux
}

// seed creates the bare repository with seedFiles on main unless it exists,
// lets it take pushes over HTTP, and serves main's files on the contents API.
func seed(ctx context.Context, s *fakegh.Server, gitBin, root, repo string) error {
	bare := filepath.Join(root, repo+".git")
	git := func(dir string, args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, gitTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, gitBin, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=fakegh", "GIT_AUTHOR_EMAIL=fakegh@example.invalid",
			"GIT_COMMITTER_NAME=fakegh", "GIT_COMMITTER_EMAIL=fakegh@example.invalid")
		out, err := cmd.Output()
		if err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				err = fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, exit.Stderr)
			}
		}
		return out, err
	}
	if _, err := os.Stat(bare); errors.Is(err, os.ErrNotExist) {
		work, err := os.MkdirTemp("", "fakegh-seed-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(work)
		for path, content := range seedFiles {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(work, path)), 0o750); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(work, path), []byte(content), 0o600); err != nil {
				return err
			}
		}
		if err := os.MkdirAll(bare, 0o750); err != nil {
			return err
		}
		for _, step := range [][]string{
			{bare, "init", "-q", "--bare", "-b", "main"},
			{work, "init", "-q", "-b", "main"},
			{work, "add", "-A"},
			{work, "commit", "-q", "-m", "seed"},
			{work, "push", "-q", bare, "main"},
		} {
			if _, err := git(step[0], step[1:]...); err != nil {
				return err
			}
		}
	}
	if _, err := git(bare, "config", "http.receivepack", "true"); err != nil {
		return err
	}
	for path := range seedFiles {
		content, err := git(bare, "show", "main:"+path)
		if err != nil {
			return err
		}
		s.SetFile(path, string(content))
	}
	return nil
}
