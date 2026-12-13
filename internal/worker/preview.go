package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/autobutler-org/factory/internal/repoconfig"
	"github.com/autobutler-org/factory/internal/sessionexec"
)

const (
	defaultPreviewStartTimeout = 5 * time.Minute
	defaultPreviewPollInterval = 250 * time.Millisecond
	previewProbeTimeout        = 2 * time.Second
)

// preview runs the repository's [preview] server on the pushed branch, probes
// readiness on loopback, reports starting and ready to the factory server, and
// stays alive until the step's lease is dropped, the worker shuts down, or the
// preview process exits unexpectedly.
func (s *stepRun) preview(ctx context.Context) outcome {
	t, cfg, failed := s.prepare(ctx)
	if failed != nil {
		return *failed
	}
	if cfg.Preview == nil {
		return final(fmt.Errorf("the repository has no [preview] configuration in %s", repoconfig.Path))
	}
	if err := t.refreshRemote(ctx); err != nil {
		return retry(err)
	}
	head, err := t.head(ctx)
	if err != nil {
		return retry(err)
	}

	port := cfg.Preview.Port
	rep := PreviewReport{
		WorkerID:  s.e.workerID,
		Port:      port,
		Branch:    t.branch,
		CommitSHA: head,
		State:     "starting",
	}
	if cfg.Preview.TTL > 0 {
		rep.TTL = cfg.Preview.TTL.String()
	}
	if err := s.e.cfg.Client.ReportPreview(ctx, s.claim.Step.ID, rep); err != nil {
		return retry(err)
	}
	s.e.stage(ctx, s.claim, stagePreviewStarting)

	runner := s.e.cfg.Runner
	if runner == nil {
		runner = sessionexec.Local{}
	}
	out := s.e.cfg.Output
	if out == nil {
		out = io.Discard
	}
	sw := &syncWriter{w: out}

	cmdCtx, cancelCmd := context.WithCancel(ctx)
	defer cancelCmd()

	cmdErrCh := make(chan error, 1)
	go func() {
		cmdErrCh <- runner.Run(cmdCtx, sessionexec.Spec{
			Argv:     []string{"sh", "-c", cfg.Preview.Command},
			Dir:      t.dir,
			EnvMode:  sessionexec.EnvPreview,
			ExtraEnv: []string{"PORT=" + strconv.Itoa(port), "HOST=0.0.0.0"},
			Stdout:   sw,
			Stderr:   sw,
		})
	}()

	startTimeout := s.e.cfg.previewReadyTimeout
	if startTimeout <= 0 {
		startTimeout = defaultPreviewStartTimeout
	}
	pollInterval := s.e.cfg.previewPollInterval
	if pollInterval <= 0 {
		pollInterval = defaultPreviewPollInterval
	}

	if err := waitPreviewReady(ctx, port, cfg.Preview.ReadyPath, startTimeout, pollInterval, cmdErrCh); err != nil {
		cancelCmd()
		// Drain cmdErrCh if the process has not exited yet.
		if !errors.Is(err, errPreviewExitedEarly) {
			<-cmdErrCh
		}
		if ctx.Err() != nil {
			return retry(ctx.Err())
		}
		return final(err)
	}

	rep.State = "ready"
	if err := s.e.cfg.Client.ReportPreview(ctx, s.claim.Step.ID, rep); err != nil {
		cancelCmd()
		<-cmdErrCh
		return retry(err)
	}
	s.e.stage(ctx, s.claim, stagePreviewReady)

	select {
	case <-ctx.Done():
		cancelCmd()
		<-cmdErrCh
		return retry(ctx.Err())
	case err := <-cmdErrCh:
		cancelCmd()
		if ctx.Err() != nil {
			return retry(ctx.Err())
		}
		if err == nil {
			return final(errors.New("preview process exited unexpectedly with status 0"))
		}
		return final(fmt.Errorf("preview process exited unexpectedly: %w", err))
	}
}

var errPreviewExitedEarly = errors.New("preview command exited before becoming ready")

func waitPreviewReady(ctx context.Context, port int, readyPath string, timeout, interval time.Duration, cmdErrCh <-chan error) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	client := &http.Client{
		Timeout: previewProbeTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	probe := func() bool {
		probeCtx, cancel := context.WithTimeout(ctx, previewProbeTimeout)
		defer cancel()
		return probePreview(probeCtx, client, port, readyPath)
	}

	for {
		if probe() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-cmdErrCh:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err == nil {
				return fmt.Errorf("%w (exit status 0)", errPreviewExitedEarly)
			}
			return fmt.Errorf("%w: %w", errPreviewExitedEarly, err)
		case <-timer.C:
			return fmt.Errorf("preview did not become ready on port %d within %s", port, timeout)
		case <-ticker.C:
		}
	}
}

func probePreview(ctx context.Context, client *http.Client, port int, readyPath string) bool {
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	if readyPath == "" {
		var d net.Dialer
		conn, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+readyPath, nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode <= 399
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}
