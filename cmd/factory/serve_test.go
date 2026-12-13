package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/codehost"
	"github.com/autobutler-org/factory/internal/db"
	"github.com/autobutler-org/factory/internal/db/dbtest"
)

func TestServeRefusesBeforeListening(t *testing.T) {
	t.Setenv("FACTORY_API_TOKEN", "")
	t.Setenv(db.DatabaseURLEnv, "")
	t.Setenv(webhookSecretEnv, "")
	t.Setenv(jiraWebhookSecretEnv, "")
	t.Setenv(oidcSecretEnv, "")
	t.Setenv(modelAPIKeyEnv, "")
	oidc := []string{"--oidc-issuer", "https://id.example", "--oidc-client-id", "factory", "--oidc-roles", "admins=admin", "--public-url", "https://factory.example"}
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStderr string
	}{
		{name: "help", args: []string{"--help"}},
		{name: "extra argument", args: []string{"now"}, wantCode: 2, wantStderr: "unexpected argument"},
		{name: "bad addr", args: []string{"--addr", "nope"}, wantCode: 2, wantStderr: "--addr"},
		{name: "public bind without a token", args: []string{"--addr", "0.0.0.0:8080"}, wantCode: 2, wantStderr: "Set FACTORY_API_TOKEN"},
		{name: "all interfaces without a token", args: []string{"--addr", ":8080"}, wantCode: 2, wantStderr: "--allow-unauthenticated"},
		{name: "public bind allowed without authentication", args: []string{"--addr", ":8080", "--allow-unauthenticated"}, wantCode: 1, wantStderr: db.ErrNoDatabaseURL.Error()},
		{name: "CLI client without an issuer", args: []string{"--oidc-cli-client-id", "factory-cli"}, wantCode: 2, wantStderr: "--oidc-issuer"},
		{name: "zero attempts", args: []string{"--max-attempts", "0"}, wantCode: 2, wantStderr: "max-attempts"},
		{name: "bad duration", args: []string{"--lease", "soon"}, wantCode: 2, wantStderr: "lease"},
		{name: "no database", args: nil, wantCode: 1, wantStderr: db.ErrNoDatabaseURL.Error()},
		{name: "app id without a key", args: []string{"--github-app-id", "12345"}, wantCode: 2, wantStderr: "--github-app-key-file"},
		{name: "key without an app id", args: []string{"--github-app-key-file", "app.pem"}, wantCode: 2, wantStderr: "--github-app-id"},
		{name: "launcher without an image", args: []string{"--launcher", "--launcher-server-url", "http://f:8080"}, wantCode: 2, wantStderr: "--launcher-image"},
		{name: "launcher without a server URL", args: []string{"--launcher", "--launcher-image", "w:1"}, wantCode: 2, wantStderr: "--launcher-server-url"},
		{name: "launcher with no room", args: []string{"--launcher", "--launcher-image", "w:1", "--launcher-server-url", "http://f:8080", "--launcher-max-sandboxes", "0"}, wantCode: 2, wantStderr: "--launcher-max-sandboxes"},
		{name: "launcher negative max previews", args: []string{"--launcher", "--launcher-image", "w:1", "--launcher-server-url", "http://f:8080", "--launcher-max-previews", "-1"}, wantCode: 2, wantStderr: "--launcher-max-previews"},
		{name: "launcher negative max previews per repo", args: []string{"--launcher", "--launcher-image", "w:1", "--launcher-server-url", "http://f:8080", "--launcher-max-previews-per-repo", "-1"}, wantCode: 2, wantStderr: "--launcher-max-previews-per-repo"},
		{name: "launcher polling faster than it passes", args: []string{"--launcher", "--launcher-image", "w:1", "--launcher-server-url", "http://f:8080", "--launcher-poll-interval", "1s"}, wantCode: 2, wantStderr: "--launcher-poll-interval"},
		{name: "bad toleration", args: []string{"--launcher-tolerations", "a=b"}, wantCode: 2, wantStderr: "--launcher-tolerations"},
		{name: "bad resources", args: []string{"--launcher-limits", "gpu=1"}, wantCode: 2, wantStderr: "--launcher-limits"},
		{name: "bad node selector", args: []string{"--launcher-node-selector", "novalue"}, wantCode: 2, wantStderr: "--launcher-node-selector"},
		{name: "launcher outside a cluster", args: []string{"--launcher", "--launcher-image", "w:1", "--launcher-server-url", "http://f:8080"}, wantCode: 1, wantStderr: "--launcher=false"},
		// Without the secret the owners still limit the repos of enqueued work (#18).
		{name: "webhook orgs without a secret", args: []string{"--github-webhook-orgs", "autobutler-org"}, wantCode: 1, wantStderr: db.ErrNoDatabaseURL.Error()},
		{name: "issuer without a client", args: []string{"--oidc-issuer", "https://id.example"}, wantCode: 2, wantStderr: "--oidc-client-id"},
		{name: "client without an issuer", args: []string{"--oidc-client-id", "factory"}, wantCode: 2, wantStderr: "--oidc-issuer"},
		{name: "sign-in without a secret", args: oidc, wantCode: 2, wantStderr: oidcSecretEnv},
		{name: "missing key file", args: []string{"--github-app-id", "1", "--github-app-key-file", "/nonexistent/app.pem"}, wantCode: 1, wantStderr: "/nonexistent/app.pem"},
		{name: "jira bad repo source", args: []string{"--jira-repo-source", "bogus"}, wantCode: 2, wantStderr: "--jira-repo-source"},
		{name: "jira custom field without field id", args: []string{"--jira-repo-source", "custom_field"}, wantCode: 2, wantStderr: "--jira-repo-field"},
		{name: "jira bad status map", args: []string{"--jira-status-map", "QA=shipped"}, wantCode: 2, wantStderr: "--jira-status-map"},
		{name: "jira bad base url", args: []string{"--jira-base-url", "jira.example.com"}, wantCode: 2, wantStderr: "--jira-base-url"},
		{name: "bad trusted proxies", args: []string{"--trusted-proxies", "not-a-cidr"}, wantCode: 2, wantStderr: "--trusted-proxies"},
		{name: "bad trusted proxy IP without prefix", args: []string{"--trusted-proxies", "10.0.0.1"}, wantCode: 2, wantStderr: "--trusted-proxies"},
		{name: "valid trusted proxies passes validation", args: []string{"--trusted-proxies", "10.244.0.0/16, fd00::/8"}, wantCode: 1, wantStderr: db.ErrNoDatabaseURL.Error()},
		{name: "bad metrics addr", args: []string{"--metrics-addr", "nope"}, wantCode: 2, wantStderr: "--metrics-addr"},
		{name: "valid metrics addr passes validation", args: []string{"--metrics-addr", "127.0.0.1:9090"}, wantCode: 1, wantStderr: db.ErrNoDatabaseURL.Error()},
		{name: "bad internal addr", args: []string{"--internal-addr", "nope"}, wantCode: 2, wantStderr: "--internal-addr"},
		{name: "valid internal addr passes validation", args: []string{"--internal-addr", "127.0.0.1:8081"}, wantCode: 1, wantStderr: db.ErrNoDatabaseURL.Error()},
		{name: "bad public url without oidc", args: []string{"--public-url", "factory.example.com"}, wantCode: 2, wantStderr: "--public-url"},
		{name: "valid public url without oidc passes validation", args: []string{"--public-url", "https://factory.example.com"}, wantCode: 1, wantStderr: db.ErrNoDatabaseURL.Error()},
		{name: "bad model proxy upstream", args: []string{"--model-proxy-upstream", "api.anthropic.com"}, wantCode: 2, wantStderr: "--model-proxy-upstream"},
		{name: "bad preview domain with scheme", args: []string{"--preview-domain", "https://previews.example.dev"}, wantCode: 2, wantStderr: "--preview-domain"},
		{name: "bad preview default ttl", args: []string{"--preview-default-ttl", "0s"}, wantCode: 2, wantStderr: "--preview-default-ttl"},
		{name: "preview max ttl below default", args: []string{"--preview-default-ttl", "10h", "--preview-max-ttl", "8h"}, wantCode: 2, wantStderr: "--preview-max-ttl"},
		{name: "bad preview max request bytes", args: []string{"--preview-max-request-bytes", "0"}, wantCode: 2, wantStderr: "--preview-max-request-bytes"},
		{name: "bad preview idle timeout", args: []string{"--preview-idle-timeout", "0s"}, wantCode: 2, wantStderr: "--preview-idle-timeout"},
		{name: "valid preview flags pass validation", args: []string{"--preview-domain", "previews.example.dev", "--preview-default-ttl", "4h", "--preview-max-ttl", "12h"}, wantCode: 1, wantStderr: db.ErrNoDatabaseURL.Error()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if got := run(context.Background(), append([]string{"serve"}, tt.args...), &stdout, &stderr); got != tt.wantCode {
				t.Errorf("exit code = %d, want %d (stderr %q)", got, tt.wantCode, stderr.String())
			}
			if !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), tt.wantStderr)
			}
		})
	}
}

func TestServeRefusesAWebhookSecretWithoutOrgs(t *testing.T) {
	t.Setenv(webhookSecretEnv, "s3cret")
	var stdout, stderr bytes.Buffer
	if got := run(context.Background(), []string{"serve"}, &stdout, &stderr); got != 2 {
		t.Errorf("exit code = %d, want 2 (stderr %q)", got, stderr.String())
	}
	if !strings.Contains(stderr.String(), "--github-webhook-orgs") || strings.Contains(stderr.String(), "s3cret") {
		t.Errorf("stderr = %q, want it to name --github-webhook-orgs and not the secret", stderr.String())
	}
}

func TestServeRefusesAJiraWebhookSecretWithoutProjects(t *testing.T) {
	t.Setenv(webhookSecretEnv, "")
	t.Setenv(jiraWebhookSecretEnv, "jira-s3cret")
	var stdout, stderr bytes.Buffer
	if got := run(context.Background(), []string{"serve"}, &stdout, &stderr); got != 2 {
		t.Errorf("exit code = %d, want 2 (stderr %q)", got, stderr.String())
	}
	if !strings.Contains(stderr.String(), "--jira-projects") || strings.Contains(stderr.String(), "jira-s3cret") {
		t.Errorf("stderr = %q, want it to name --jira-projects and not the secret", stderr.String())
	}
}

func TestServeAcceptsValidJiraConfig(t *testing.T) {
	t.Setenv("FACTORY_API_TOKEN", "")
	t.Setenv(db.DatabaseURLEnv, "")
	t.Setenv(webhookSecretEnv, "")
	t.Setenv(jiraWebhookSecretEnv, "jira-s3cret")
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{
		"serve", "--jira-projects", "FAC,ENG",
		"--jira-base-url", "https://autobutler.atlassian.net",
		"--jira-repo-source", "labels", "--jira-repo-prefix", "repo:", "--jira-repo-org", "autobutler-org",
		"--jira-status-map", "Triage=design,QA=in_review",
	}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), db.ErrNoDatabaseURL.Error()) {
		t.Errorf("exit %d, stderr %q; want 1 (%s)", code, stderr.String(), db.ErrNoDatabaseURL)
	}
}

// TestServeRefusesABadAppKeyWithoutEchoingIt names the key file, not its
// contents.
func TestServeRefusesABadAppKeyWithoutEchoingIt(t *testing.T) {
	t.Setenv("FACTORY_API_TOKEN", "")
	keyFile := filepath.Join(t.TempDir(), "app.pem")
	const secret = "-----BEGIN RSA PRIVATE KEY-----\nc2VjcmV0LWtleS1ieXRlcw==\n-----END RSA PRIVATE KEY-----\n"
	if err := os.WriteFile(keyFile, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FACTORY_GITHUB_APP_ID", "12345")
	t.Setenv("FACTORY_GITHUB_APP_KEY_FILE", keyFile)
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"serve"}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), keyFile) || strings.Contains(stderr.String(), "c2VjcmV0") {
		t.Fatalf("exit %d, stderr %q; want 1, the file name, and not the key", code, stderr.String())
	}
}

func TestServeRefusesAnUnmigratedDatabase(t *testing.T) {
	t.Setenv("FACTORY_API_TOKEN", "")
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"serve", "--addr", "127.0.0.1:0", "--database-url", dbtest.URL(t)}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "run `factory migrate up`") {
		t.Fatalf("exit %d, stderr %q; want 1 and the fix", code, stderr.String())
	}
}

func TestServeShutsDownGracefully(t *testing.T) {
	t.Setenv("FACTORY_API_TOKEN", "")
	databaseURL := dbtest.URL(t)
	if err := db.Up(databaseURL); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	var stdout, stderr bytes.Buffer
	code := run(ctx, []string{"serve", "--addr", "127.0.0.1:0", "--database-url", databaseURL}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	for _, want := range []string{"loopback only", "stopped"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("log %q does not mention %q", stderr.String(), want)
		}
	}
}

// TestServeWarnsWhenUnauthenticatedOnAPublicAddress: with
// --allow-unauthenticated a public bind starts, and says at startup that
// anyone who reaches it is admin.
func TestServeWarnsWhenUnauthenticatedOnAPublicAddress(t *testing.T) {
	t.Setenv("FACTORY_API_TOKEN", "")
	databaseURL := dbtest.URL(t)
	if err := db.Up(databaseURL); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	var stdout, stderr bytes.Buffer
	code := run(ctx, []string{"serve", "--addr", "0.0.0.0:0", "--allow-unauthenticated", "--database-url", databaseURL}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stderr.String(), `"level":"WARN","msg":"serving without authentication`) {
		t.Errorf("exit %d, log %q; want a startup warning", code, stderr.String())
	}
}

func TestListenAddress(t *testing.T) {
	for _, tt := range []struct {
		addr   string
		authOn bool
		want   string
	}{
		{"", false, "127.0.0.1:8080"},
		{"", true, ":8080"},
		{"10.0.0.1:9000", false, "10.0.0.1:9000"},
		{"127.0.0.1:9000", true, "127.0.0.1:9000"},
	} {
		if got := listenAddress(tt.addr, tt.authOn); got != tt.want {
			t.Errorf("listenAddress(%q, %v) = %q, want %q", tt.addr, tt.authOn, got, tt.want)
		}
	}
}

// TestGitHubAppCommitIdentity offers the bot's commit identity on github.com
// only, whose noreply domain is the one it knows.
func TestGitHubAppCommitIdentity(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, appID, api    string
		wantMint, wantIdent bool
	}{
		{"no app", "", codehost.DefaultGitHubAPI, false, false},
		{"github.com", "1", codehost.DefaultGitHubAPI, true, true},
		{"github.com with a trailing slash", "1", codehost.DefaultGitHubAPI + "/", true, true},
		{"enterprise server", "1", "https://ghe.example.com/api/v3", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mint, identity, err := githubApp(tc.appID, keyFile, tc.api)
			if err != nil || (mint != nil) != tc.wantMint || (identity != nil) != tc.wantIdent {
				t.Errorf("githubApp = mint %v, identity %v, %v; want mint %v, identity %v", mint != nil, identity != nil, err, tc.wantMint, tc.wantIdent)
			}
		})
	}
}

func TestServeRefusesBadSignInSettings(t *testing.T) {
	t.Setenv(oidcSecretEnv, "s3cret")
	oidc := []string{"serve", "--oidc-issuer", "https://id.example", "--oidc-client-id", "factory", "--oidc-roles", "admins=admin", "--public-url", "https://factory.example"}
	for flag, value := range map[string]string{"--oidc-roles": "admins", "--public-url": "factory.example"} {
		var stdout, stderr bytes.Buffer
		if code := run(context.Background(), append(slices.Clone(oidc), flag, value), &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), flag) {
			t.Errorf("%s %s: exit %d, stderr %q; want 2 naming %s", flag, value, code, stderr.String(), flag)
		}
	}
}

func TestServeRefusesAnUnreachableIssuer(t *testing.T) {
	t.Setenv("FACTORY_API_TOKEN", "t")
	t.Setenv(oidcSecretEnv, "s3cret")
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{
		"serve", "--oidc-issuer", "http://127.0.0.1:1", "--oidc-client-id", "factory",
		"--oidc-roles", "admins=admin", "--public-url", "https://factory.example",
	}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "--oidc-issuer") || strings.Contains(stderr.String(), "s3cret") {
		t.Errorf("exit %d, stderr %q; want 1, naming --oidc-issuer and never the secret", code, stderr.String())
	}
}

func TestServeRefusesLauncherModelKeySecretWithModelProxy(t *testing.T) {
	t.Setenv("FACTORY_API_TOKEN", "")
	t.Setenv(db.DatabaseURLEnv, "")
	t.Setenv(modelAPIKeyEnv, "sk-ant-super-secret")
	base := []string{"serve", "--launcher", "--launcher-image", "w:1", "--launcher-server-url", "http://f:8080"}

	// Explicitly setting --launcher-model-key-secret alongside ANTHROPIC_API_KEY is a usage error.
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), append(slices.Clone(base), "--launcher-model-key-secret", "factory-model-api-key"), &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "--launcher-model-key-secret") || strings.Contains(stderr.String(), "sk-ant-super-secret") {
		t.Errorf("explicit flag: exit %d, stderr %q; want 2 naming --launcher-model-key-secret and never the key", code, stderr.String())
	}

	// Leaving --launcher-model-key-secret at its default passes validation (and fails later outside a cluster).
	stdout.Reset()
	stderr.Reset()
	code = run(t.Context(), base, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "--launcher=false") {
		t.Errorf("default flag: exit %d, stderr %q; want 1 (in-cluster config)", code, stderr.String())
	}
}
