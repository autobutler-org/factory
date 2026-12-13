package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/autobutler-org/factory/internal/api"
	"github.com/autobutler-org/factory/internal/codehost"
	"github.com/autobutler-org/factory/internal/db"
	"github.com/autobutler-org/factory/internal/doctor"
	"github.com/autobutler-org/factory/internal/lease"
	"github.com/autobutler-org/factory/internal/modelproxy"
	"github.com/autobutler-org/factory/internal/previewproxy"
	"github.com/autobutler-org/factory/internal/sandbox"
	"github.com/autobutler-org/factory/internal/server"
	"github.com/autobutler-org/factory/internal/signin"
	"github.com/autobutler-org/factory/internal/telemetry"
	"github.com/autobutler-org/factory/internal/work"
)

const (
	shutdownTimeout = 10 * time.Second
	apiTokenEnv     = "FACTORY_API_TOKEN"
	modelAPIKeyEnv  = "ANTHROPIC_API_KEY"
)

func serveCommand() command {
	return command{
		name:    "serve",
		summary: "Serve the HTTP API and the web UI.",
		about: `Serve the HTTP API until interrupted, then shut down gracefully.
Refuses to start against a database that is behind this binary's migrations.
Serves Prometheus metrics at /metrics, without the token (docs/observability.md).
The --launcher flags start worker sandboxes as Kubernetes Jobs and need
in-cluster config.`,
		env: `  FACTORY_API_TOKEN    the bootstrap admin token: with it set, /api/v1 needs
                       it or another credential. With neither it nor
                       --oidc-issuer, authentication is off: --addr must be a
                       loopback address (or --allow-unauthenticated given)
                       and a request without a token acts as the local admin.
                       With --launcher it cannot act as a worker: workers
                       register with their pod's ServiceAccount token.
  FACTORY_OIDC_CLIENT_SECRET
                       the OIDC client secret, with --oidc-issuer. Environment
                       only.
  OTEL_EXPORTER_OTLP_ENDPOINT
                       when set, spans are exported there over OTLP/HTTP, with
                       the other OTEL_EXPORTER_OTLP_* settings. Unset, nothing
                       is exported (docs/observability.md).
  FACTORY_GITHUB_WEBHOOK_SECRET
                       the GitHub webhook's secret. When set, POST
                       /webhooks/github takes deliveries from the owners in
                       --github-webhook-orgs.
  FACTORY_JIRA_WEBHOOK_SECRET
                       the Jira webhook's secret. When set, POST
                       /webhooks/jira takes deliveries for the projects in
                       --jira-projects.
  ANTHROPIC_API_KEY    when set, the server proxies Anthropic model API calls
                       at /proxy/anthropic/ for worker sandboxes using
                       per-sandbox tokens, and worker pods do not mount the
                       real key. Environment only.`,
		fromEnv: true,
		setup:   serveSetup,
	}
}

func serveSetup(fs *flag.FlagSet) runner {
	addr := fs.String("addr", "", "listen `address` (default 127.0.0.1:8080 with authentication off, :8080 with it on)")
	internalAddr := fs.String("internal-addr", "", "separate listen `address` for internal cluster traffic including worker protocol routes; when set, --addr excludes worker routes")
	metricsAddr := fs.String("metrics-addr", "", "separate listen `address` for GET /metrics; when set, /metrics is not served on --addr")
	trustedProxies := fs.String("trusted-proxies", "", "comma-separated `CIDRs` of reverse proxies whose X-Forwarded-For and X-Forwarded-Proto headers are trusted (empty trusts none)")
	allowUnauthenticated := fs.Bool("allow-unauthenticated", false, "serve on a non-loopback --addr with authentication off (no FACTORY_API_TOKEN, no --oidc-issuer): anyone who reaches it is admin")
	databaseURL := fs.String("database-url", "", "Postgres `URL`")
	defaults := lease.DefaultPolicy()
	leaseFor := fs.Duration("lease", defaults.Lease, "how long a claim lasts without a heartbeat; a worker silent this long is marked gone")
	stuckAfter := fs.Duration("stuck-after", defaults.StuckAfter, "revoke a claim with no stage report for this long and count an attempt")
	maxAttempts := fs.Int("max-attempts", defaults.MaxAttempts, "failed attempts before a step or item is failed")
	retryDelay := fs.Duration("retry-delay", defaults.RetryDelay, "wait before handing out a retried step or item")
	appID := fs.String("github-app-id", "", "GitHub App `ID` that mints workers' repository tokens; set it with --github-app-key-file, or leave both unset")
	appKeyFile := fs.String("github-app-key-file", "", "the GitHub App's PEM private key `file`")
	githubAPI := fs.String("github-api-url", codehost.DefaultGitHubAPI, "GitHub REST API base `URL`")
	webhookOrgs := fs.String("github-webhook-orgs", "", "comma-separated repository `owners` the factory takes work for: the only owners whose GitHub webhooks POST /webhooks/github takes (required with "+
		webhookSecretEnv+"), and whose repositories enqueued work may name. Unset, enqueued work may name any repository")
	labelPrefix := fs.String("github-label-prefix", "factory:", "`prefix` of the GitHub issue labels that name a state: design, ready and blocked")
	modelProxyUpstream := fs.String("model-proxy-upstream", modelproxy.DefaultUpstream, "Anthropic API base `URL` for the model proxy (used when "+modelAPIKeyEnv+" is set)")
	previewDomain := fs.String("preview-domain", "", "base DNS `domain` for live preview URLs and the authenticated preview proxy (for example previews.example.dev); empty disables preview proxying")
	previewDefaultTTL := fs.Duration("preview-default-ttl", work.DefaultPreviewTTL, "default live preview lifetime when a repository's .factory/config.toml sets none")
	previewMaxTTL := fs.Duration("preview-max-ttl", 24*time.Hour, "maximum live preview lifetime; caps any repository's configured TTL")
	previewMaxRequestBytes := fs.Int64("preview-max-request-bytes", previewproxy.DefaultMaxRequestBytes, "maximum request body size in `bytes` forwarded to a live preview server")
	previewIdleTimeout := fs.Duration("preview-idle-timeout", previewproxy.DefaultIdleTimeout, "idle connection `timeout` for upstream live preview proxy connections")
	jira := addJiraFlags(fs)
	launch := addLauncherFlags(fs)
	signIn := addSignInFlags(fs)
	return func(ctx context.Context, _ []string, s streams) int {
		stderr := s.err
		policy := lease.Policy{Lease: *leaseFor, StuckAfter: *stuckAfter, MaxAttempts: *maxAttempts, RetryDelay: *retryDelay}
		if err := policy.Validate(); err != nil {
			fmt.Fprintf(stderr, "factory serve: %v\nRun 'factory serve --help' for usage.\n", err)
			return 2
		}
		signInConfig, publicURL, signInOn, err := signIn.config()
		if err != nil {
			fmt.Fprintf(stderr, "factory serve: %v\nRun 'factory serve --help' for usage.\n", err)
			return 2
		}
		proxies, err := parseTrustedProxies(*trustedProxies)
		if err != nil {
			fmt.Fprintf(stderr, "factory serve: %v\nRun 'factory serve --help' for usage.\n", err)
			return 2
		}
		// The shared token is the bootstrap admin until it is retired (#15).
		token := os.Getenv(apiTokenEnv)
		authOn := token != "" || signInOn
		listen := listenAddress(*addr, authOn)
		host, _, err := net.SplitHostPort(listen)
		if err != nil {
			fmt.Fprintf(stderr, "factory serve: --addr %q is not host:port (%v). Use, for example, --addr 127.0.0.1:8080.\n", listen, err)
			return 2
		}
		if *internalAddr != "" {
			if _, _, err := net.SplitHostPort(*internalAddr); err != nil {
				fmt.Fprintf(stderr, "factory serve: --internal-addr %q is not host:port (%v). Use, for example, --internal-addr 0.0.0.0:8081.\n", *internalAddr, err)
				return 2
			}
		}
		if *metricsAddr != "" {
			if _, _, err := net.SplitHostPort(*metricsAddr); err != nil {
				fmt.Fprintf(stderr, "factory serve: --metrics-addr %q is not host:port (%v). Use, for example, --metrics-addr 0.0.0.0:9090.\n", *metricsAddr, err)
				return 2
			}
		}
		public := !isLoopback(host)
		if !authOn && public && !*allowUnauthenticated {
			fmt.Fprintf(stderr, "factory serve: authentication is off (no %s, no --oidc-issuer), so the API would be open to anyone on %s. "+
				"Set %s or turn on sign-in, bind to loopback with --addr 127.0.0.1:8080, or pass --allow-unauthenticated if that is what you mean.\n",
				apiTokenEnv, listen, apiTokenEnv)
			return 2
		}
		if (*appID == "") != (*appKeyFile == "") {
			fmt.Fprintf(stderr, "factory serve: set both --github-app-id and --github-app-key-file to mint repository tokens, or neither.\n")
			return 2
		}
		logger := slog.New(telemetry.LogHandler(slog.NewJSONHandler(stderr, nil)))
		owners := splitList(*webhookOrgs)
		inputs, err := inputAdapters(os.Getenv(webhookSecretEnv), owners, *labelPrefix, os.Getenv(jiraWebhookSecretEnv), jira, logger)
		if err != nil {
			fmt.Fprintf(stderr, "factory serve: %v\n", err)
			return 2
		}
		jobsConfig, err := launch.jobsConfig()
		if err != nil {
			fmt.Fprintf(stderr, "factory serve: %v\nRun 'factory serve --help' for usage.\n", err)
			return 2
		}
		proxyUpstreamURL, err := parseUpstreamURL(*modelProxyUpstream)
		if err != nil {
			fmt.Fprintf(stderr, "factory serve: --model-proxy-upstream %v\nRun 'factory serve --help' for usage.\n", err)
			return 2
		}
		var normalizedPreviewDomain string
		if *previewDomain != "" {
			normalizedPreviewDomain, err = previewproxy.NormalizeDomain(*previewDomain)
			if err != nil {
				fmt.Fprintf(stderr, "factory serve: --preview-domain: %v\nRun 'factory serve --help' for usage.\n", err)
				return 2
			}
		}
		switch {
		case *previewDefaultTTL <= 0:
			fmt.Fprintf(stderr, "factory serve: --preview-default-ttl must be positive\nRun 'factory serve --help' for usage.\n")
			return 2
		case *previewMaxTTL <= 0:
			fmt.Fprintf(stderr, "factory serve: --preview-max-ttl must be positive\nRun 'factory serve --help' for usage.\n")
			return 2
		case *previewMaxTTL < *previewDefaultTTL:
			fmt.Fprintf(stderr, "factory serve: --preview-max-ttl (%s) must be at least --preview-default-ttl (%s)\nRun 'factory serve --help' for usage.\n", *previewMaxTTL, *previewDefaultTTL)
			return 2
		case *previewMaxRequestBytes <= 0:
			fmt.Fprintf(stderr, "factory serve: --preview-max-request-bytes must be positive\nRun 'factory serve --help' for usage.\n")
			return 2
		case *previewIdleTimeout <= 0:
			fmt.Fprintf(stderr, "factory serve: --preview-idle-timeout must be positive\nRun 'factory serve --help' for usage.\n")
			return 2
		}
		modelAPIKey := os.Getenv(modelAPIKeyEnv)
		if modelAPIKey != "" && *launch.enabled {
			modelKeySecretSet := false
			fs.Visit(func(f *flag.Flag) {
				if f.Name == "launcher-model-key-secret" {
					modelKeySecretSet = true
				}
			})
			if modelKeySecretSet && *launch.modelKeySecret != "" {
				fmt.Fprintf(stderr, "factory serve: --launcher-model-key-secret cannot be set with %s: "+
					"when %s is set on the server, worker pods use the model proxy instead of mounting the real key. "+
					"Unset --launcher-model-key-secret (or FACTORY_LAUNCHER_MODEL_KEY_SECRET), or unset %s.\n",
					modelAPIKeyEnv, modelAPIKeyEnv, modelAPIKeyEnv)
				return 2
			}
			jobsConfig.ModelProxy = true
			jobsConfig.ModelKeySecret = ""
		}
		app, commitIdentity, err := githubApp(*appID, *appKeyFile, *githubAPI)
		if err != nil {
			fmt.Fprintf(stderr, "factory serve: %v\n", err)
			return 1
		}
		var jobs *sandbox.Jobs
		if *launch.enabled {
			if jobs, err = newJobs(jobsConfig); err != nil {
				fmt.Fprintf(stderr, "factory serve: %v\n", err)
				return 1
			}
		}
		var provider *signin.Provider
		if signInOn {
			if provider, err = signin.New(ctx, signInConfig); err != nil {
				fmt.Fprintf(stderr, "factory serve: %v. Check --oidc-issuer and that this server can reach it.\n", err)
				return 1
			}
		}
		if *databaseURL == "" {
			fmt.Fprintf(stderr, "factory serve: %v\n", db.ErrNoDatabaseURL)
			return 1
		}

		tracing, err := telemetry.NewTracing(ctx, "factory", version)
		if err != nil {
			fmt.Fprintf(stderr, "factory serve: %v. Fix the OTEL_EXPORTER_OTLP_* settings, or unset %s to trace nothing.\n", err, telemetry.EndpointEnv)
			return 1
		}
		defer shutdownTracing(ctx, tracing, logger)
		pool, err := db.Open(ctx, *databaseURL)
		if err != nil {
			fmt.Fprintf(stderr, "factory serve: %v\n", err)
			return 1
		}
		defer pool.Close()
		if err := db.CheckMigrated(ctx, pool); err != nil {
			fmt.Fprintf(stderr, "factory serve: %v\n", err)
			return 1
		}

		ready := func(ctx context.Context) error {
			if _, err := db.New(pool).Ping(ctx); err != nil {
				return fmt.Errorf("database unreachable: %w", err)
			}
			return db.CheckMigrated(ctx, pool)
		}
		var mintToken func(context.Context, string) (codehost.Token, error)
		if app != nil {
			mintToken = app.Mint
		}
		svc := work.New(pool).WithPolicy(policy).WithTracer(tracing.Provider.Tracer(telemetry.TracerName)).
			WithDefaultPreviewTTL(*previewDefaultTTL).WithMaxPreviewTTL(*previewMaxTTL)
		codeHost := githubHost(mintToken, *githubAPI)
		if codeHost != nil {
			// With a GitHub App the server plans each item with its
			// repositories' .factory/config.toml; without one, with defaults.
			svc = svc.WithConfigs(work.Configs{Host: codeHost, AllowedImages: splitList(*launch.allowedImages)})
		} else {
			logger.Warn("no GitHub App is configured: items are planned with default repository settings, " +
				"not their .factory/config.toml. Set --github-app-id and --github-app-key-file to read it")
		}
		if mintToken != nil && commitIdentity == nil {
			logger.Warn("workers commit as factory, not as the GitHub App's bot: the bot's noreply email domain is known "+
				"for github.com only", "github_api_url", *githubAPI)
		}
		apiConfig := api.Config{
			Work: svc, Ready: ready, Token: token, Logger: logger, MintToken: mintToken, CommitIdentity: commitIdentity,
			UI: server.UI(server.Public()), Version: version, Doctor: serverChecks(ready, app, jobs, svc), SignIn: provider,
			Adapters: inputs, RepoOwners: owners, Resolvers: referenceResolvers(app, owners, *githubAPI),
			TrustedProxies: proxies, PublicURL: publicURL,
		}
		if jobs != nil {
			// Assigned only when set: a nil *Jobs in the interface would not be nil.
			apiConfig.Sandboxes = jobs
			// The launcher's workers authenticate as their pods (#15).
			apiConfig.IdentifyWorker = jobs.Identify
		}
		if modelAPIKey != "" {
			proxyHandler, err := modelproxy.New(modelproxy.Config{
				Upstream: proxyUpstreamURL,
				APIKey:   modelAPIKey,
				Logger:   logger,
				Authenticate: func(ctx context.Context, tok string) (modelproxy.Principal, error) {
					p, err := svc.WorkerByModelProxyToken(ctx, tok)
					if err != nil {
						return modelproxy.Principal{}, err
					}
					return modelproxy.Principal{WorkerID: p.WorkerID, SandboxKey: p.SandboxKey, PodIP: p.PodIP}, nil
				},
			})
			if err != nil {
				fmt.Fprintf(stderr, "factory serve: %v\n", err)
				return 1
			}
			apiConfig.ModelProxy = proxyHandler
			logger.Info("model proxy on", "upstream", proxyUpstreamURL.String())
		}
		tel, err := telemetry.New(version, tracing)
		if err != nil {
			fmt.Fprintf(stderr, "factory serve: %v\n", err)
			return 1
		}
		defer func() { _ = tel.Shutdown(context.WithoutCancel(ctx)) }()
		workMetrics, err := tel.Work(pool)
		if err != nil {
			fmt.Fprintf(stderr, "factory serve: %v\n", err)
			return 1
		}
		if normalizedPreviewDomain != "" {
			previewPubURL := publicURL
			if previewPubURL == nil {
				previewPubURL = fallbackPublicURL(listen)
				logger.Warn("--preview-domain is set without --public-url: preview auth redirects will use "+previewPubURL.String(), "domain", normalizedPreviewDomain)
			}
			pp, err := buildPreviewProxy(normalizedPreviewDomain, previewPubURL, *previewMaxRequestBytes, *previewIdleTimeout, token, svc, tel, logger)
			if err != nil {
				fmt.Fprintf(stderr, "factory serve: %v\n", err)
				return 1
			}
			apiConfig.PreviewDomain = normalizedPreviewDomain
			apiConfig.PreviewProxy = pp
			apiConfig.PreviewMaxRequestBytes = *previewMaxRequestBytes
			logger.Info("preview proxy on", "domain", normalizedPreviewDomain, "public_url", previewPubURL.String())
		}
		publicConfig := apiConfig
		if *internalAddr != "" {
			publicConfig.ExcludeWorkerRoutes = true
		}
		var mainHandler http.Handler
		if *metricsAddr != "" {
			mainHandler = tel.Instrument(api.New(publicConfig))
		} else {
			mainHandler = tel.Handler(api.New(publicConfig))
		}
		type listenerServer struct {
			name string
			srv  *http.Server
			ln   net.Listener
		}
		var servers []listenerServer
		closeListeners := func() {
			for _, s := range servers {
				_ = s.ln.Close()
			}
		}
		listener, err := net.Listen("tcp", listen)
		if err != nil {
			fmt.Fprintf(stderr, "factory serve: listen on %s: %v. Pick a free address with --addr.\n", listen, err)
			return 1
		}
		servers = append(servers, listenerServer{name: "serving", srv: newHTTPServer(mainHandler, logger), ln: listener})
		if *internalAddr != "" {
			internalListener, err := net.Listen("tcp", *internalAddr)
			if err != nil {
				closeListeners()
				fmt.Fprintf(stderr, "factory serve: listen on %s: %v. Pick a free address with --internal-addr.\n", *internalAddr, err)
				return 1
			}
			servers = append(servers, listenerServer{name: "serving internal", srv: newHTTPServer(tel.Instrument(api.New(apiConfig)), logger), ln: internalListener})
		}
		if *metricsAddr != "" {
			metricsListener, err := net.Listen("tcp", *metricsAddr)
			if err != nil {
				closeListeners()
				fmt.Fprintf(stderr, "factory serve: listen on %s: %v. Pick a free address with --metrics-addr.\n", *metricsAddr, err)
				return 1
			}
			metricsMux := http.NewServeMux()
			metricsMux.Handle("GET /metrics", tel.MetricsHandler())
			servers = append(servers, listenerServer{name: "serving metrics", srv: newHTTPServer(metricsMux, logger), ln: metricsListener})
		}
		switch {
		case !authOn && public:
			logger.Warn("serving without authentication on a non-loopback address (--allow-unauthenticated): anyone who reaches it is admin. "+
				"Set FACTORY_API_TOKEN or turn on sign-in", "addr", listener.Addr().String())
		case !authOn:
			logger.Warn("authentication is off (no FACTORY_API_TOKEN, no --oidc-issuer): a request without an API token acts as the local admin, on loopback only", "addr", listener.Addr().String())
		}
		if provider != nil {
			logger.Info("sign-in on", "issuer", signInConfig.Issuer, "redirect_url", signInConfig.RedirectURL, "cli_client_id", signInConfig.CLIClientID)
		}
		for _, s := range servers {
			logger.Info(s.name, "addr", s.ln.Addr().String())
		}

		runCtx, stopRun := context.WithCancel(ctx)
		defer stopRun()
		reaperDone := make(chan struct{})
		go func() {
			defer close(reaperDone)
			reap(runCtx, svc, max(policy.Lease/5, time.Second), logger)
		}()
		defer func() { <-reaperDone }()
		metricsDone := make(chan struct{})
		go func() {
			defer close(metricsDone)
			workMetrics.Follow(runCtx, logger)
		}()
		defer func() { <-metricsDone }()

		// The server's own worker runs server-side steps only with the
		// launcher on, so a server without it behaves as before.
		if jobs != nil {
			l := launch.newLauncher(jobs, svc, pool, codeHost, logger)
			launcherDone := make(chan struct{})
			go func() {
				defer close(launcherDone)
				l.Run(runCtx, launcherInterval)
			}()
			defer func() { <-launcherDone }()
			logger.Info("launcher on", "namespace", jobsConfig.Namespace, "image", jobsConfig.Image, "allowed_images", *launch.allowedImages, "max_sandboxes", *launch.maxSandboxes)
		}

		type serveResult struct {
			name string
			err  error
		}
		served := make(chan serveResult, len(servers))
		for _, s := range servers {
			go func(s listenerServer) {
				err := s.srv.Serve(s.ln)
				if err != nil && !errors.Is(err, http.ErrServerClosed) {
					served <- serveResult{name: s.name, err: err}
				}
			}(s)
		}
		exitCode := 0
		select {
		case res := <-served:
			logger.Error("server stopped", "listener", res.name, "err", res.err)
			exitCode = 1
		case <-ctx.Done():
		}
		stopRun()
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
		defer cancel()
		for _, s := range servers {
			if err := s.srv.Shutdown(shutdownCtx); err != nil {
				logger.Error("graceful shutdown failed", "listener", s.name, "err", err)
				exitCode = 1
			}
		}
		if exitCode == 0 {
			logger.Info("stopped")
		}
		return exitCode
	}
}

// shutdownTracing sends the spans still buffered, giving up after
// shutdownTimeout.
func shutdownTracing(ctx context.Context, tracing telemetry.Tracing, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := tracing.Shutdown(ctx); err != nil {
		logger.Warn("could not send the last spans", "err", err)
	}
}

// serverChecks are the server side of factory doctor. app is nil without a
// GitHub App and jobs nil with the launcher off.
func serverChecks(ready func(context.Context) error, app *codehost.TokenMinter, jobs *sandbox.Jobs, svc *work.Service) func(context.Context) []doctor.Result {
	var installations, sandboxes func(context.Context) (int, error)
	if app != nil {
		installations = app.Installations
	}
	if jobs != nil {
		sandboxes = func(ctx context.Context) (int, error) {
			list, err := jobs.List(ctx)
			return len(list), err
		}
	}
	active := func(ctx context.Context) (int, error) {
		workers, err := svc.Workers(ctx)
		n := 0
		for _, w := range workers {
			if w.Kind == work.WorkerCluster && w.State == work.WorkerActive {
				n++
			}
		}
		return n, err
	}
	return func(ctx context.Context) []doctor.Result {
		return []doctor.Result{
			doctor.Database(ctx, ready),
			doctor.CodeHost(ctx, installations),
			doctor.Sandbox(ctx, sandboxes),
			doctor.Workers(ctx, active),
		}
	}
}

// githubApp returns the GitHub App that mints repository tokens, with
// appID and the private key in keyFile, and the App bot's commit identity,
// looked up on first use and then cached. Both are nil when no App is
// configured, and the identity is nil off github.com, whose noreply domain
// is the only one it knows. Errors name the file, never its contents.
func githubApp(appID, keyFile, apiURL string) (
	app *codehost.TokenMinter, identity func(context.Context) (codehost.Identity, error), err error,
) {
	if appID == "" {
		return nil, nil, nil
	}
	pemBytes, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, nil, fmt.Errorf("read --github-app-key-file: %w. Point it at the App's private key (.pem)", err)
	}
	key, err := codehost.ParsePrivateKey(pemBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("--github-app-key-file %s: %w. Download a new private key from the App's settings", keyFile, err)
	}
	minter := codehost.TokenMinter{AppID: appID, Key: key, API: apiURL}
	if strings.TrimSuffix(apiURL, "/") == codehost.DefaultGitHubAPI {
		identity = (&codehost.IdentityCache{Lookup: minter.Identity}).Get
	}
	return &minter, identity, nil
}

// reap runs the lease reaper, for item and step leases, every interval until
// ctx ends. Several replicas
// may run it at once; Reap takes rows with SKIP LOCKED.
func reap(ctx context.Context, svc *work.Service, interval time.Duration, logger *slog.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		report, err := svc.Reap(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			logger.Error("reaper pass failed", "err", err)
		case report != work.ReapReport{}:
			logger.Info("reaper pass", "expired", report.Expired, "stuck", report.Stuck,
				"steps_expired", report.StepsExpired, "steps_stuck", report.StepsStuck, "gone", report.Gone)
		}
	}
}

// listenAddress is --addr, or when it is not given the default: loopback
// with authentication off, every interface with it on.
func listenAddress(addr string, authOn bool) string {
	switch {
	case addr != "":
		return addr
	case authOn:
		return ":8080"
	}
	return "127.0.0.1:8080"
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func newHTTPServer(handler http.Handler, logger *slog.Logger) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
}

func parseTrustedProxies(raw string) ([]netip.Prefix, error) {
	items := splitList(raw)
	if len(items) == 0 {
		return nil, nil
	}
	prefixes := make([]netip.Prefix, 0, len(items))
	for _, item := range items {
		p, err := netip.ParsePrefix(item)
		if err != nil {
			return nil, fmt.Errorf("--trusted-proxies %q is not a CIDR (%w). Use comma-separated CIDRs such as 10.244.0.0/16", item, err)
		}
		prefixes = append(prefixes, p.Masked())
	}
	return prefixes, nil
}

func parseUpstreamURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%q must be an http:// or https:// URL, for example %s", raw, modelproxy.DefaultUpstream)
	}
	return u, nil
}

func fallbackPublicURL(listen string) *url.URL {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return &url.URL{Scheme: "http", Host: "127.0.0.1:8080"}
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return &url.URL{Scheme: "http", Host: net.JoinHostPort(host, port)}
}

func buildPreviewProxy(
	domain string,
	publicURL *url.URL,
	maxRequestBytes int64,
	idleTimeout time.Duration,
	sharedToken string,
	svc *work.Service,
	tel *telemetry.Telemetry,
	logger *slog.Logger,
) (*previewproxy.Proxy, error) {
	return previewproxy.New(previewproxy.Config{
		Domain:          domain,
		PublicURL:       publicURL,
		MaxRequestBytes: maxRequestBytes,
		IdleTimeout:     idleTimeout,
		SharedToken:     sharedToken,
		Logger:          logger,
		LookupPod: func(ctx context.Context, podName string) (previewproxy.Target, error) {
			t, err := svc.PreviewTargetByPod(ctx, podName)
			if err != nil {
				return previewproxy.Target{}, err
			}
			return previewproxy.Target{
				ID:         t.ID,
				WorkItemID: t.WorkItemID,
				Repo:       t.Repo,
				Branch:     t.Branch,
				CommitSHA:  t.CommitSHA,
				PodName:    t.PodName,
				PodIP:      t.PodIP,
				Port:       int(t.Port),
				URL:        t.URL,
				State:      t.State,
				StopReason: t.StopReason,
			}, nil
		},
		AuthenticateCookie: func(ctx context.Context, podName, cookieVal string) (previewproxy.Session, error) {
			s, err := svc.PreviewSession(ctx, cookieVal, podName)
			if err != nil {
				return previewproxy.Session{}, err
			}
			return previewproxy.Session{
				PodName:    s.PodName,
				WorkItemID: s.WorkItemID,
				Subject:    s.Subject,
				Name:       s.Name,
			}, nil
		},
		ExchangeCode: func(ctx context.Context, podName, code string) (previewproxy.CodeExchange, error) {
			taken, err := svc.TakePreviewAuthCode(ctx, code)
			if err != nil {
				return previewproxy.CodeExchange{}, err
			}
			if taken.PodName != podName {
				return previewproxy.CodeExchange{}, previewproxy.ErrUnauthorized
			}
			cookieVal, err := svc.CreatePreviewSession(ctx, work.NewPreviewSession{
				PodName:    taken.PodName,
				WorkItemID: taken.WorkItemID,
				Subject:    taken.Subject,
				Name:       taken.Name,
				Scopes:     taken.Scopes,
			}, work.PreviewSessionTTL)
			if err != nil {
				return previewproxy.CodeExchange{}, err
			}
			return previewproxy.CodeExchange{
				CookieValue: cookieVal,
				ReturnTo:    taken.ReturnTo,
				Subject:     taken.Subject,
				Name:        taken.Name,
			}, nil
		},
		RecordFirstOpen: func(ctx context.Context, previewID, actorName string) error {
			_, err := svc.RecordPreviewFirstOpen(ctx, previewID, work.Actor{Kind: work.ActorUser, ID: actorName})
			return err
		},
		LatestActive: func(ctx context.Context, workItemID, repo string) (previewproxy.Target, error) {
			p, err := svc.LatestActivePreview(ctx, workItemID, repo)
			if err != nil {
				return previewproxy.Target{}, err
			}
			return previewproxy.Target{
				ID:         p.ID,
				WorkItemID: p.WorkItemID,
				Repo:       p.Repo,
				Branch:     p.Branch,
				CommitSHA:  p.CommitSHA,
				PodName:    p.PodName,
				Port:       int(p.Port),
				URL:        p.URL,
				State:      p.State,
				StopReason: p.StopReason,
			}, nil
		},
		OnProxyRequest: func(statusClass string) {
			tel.RecordPreviewProxyRequest(context.Background(), statusClass)
		},
	})
}
