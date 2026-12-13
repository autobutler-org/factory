package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/url"
	"strings"

	"github.com/autobutler-org/factory/internal/adapters"
	"github.com/autobutler-org/factory/internal/adapters/github"
	"github.com/autobutler-org/factory/internal/adapters/jira"
	"github.com/autobutler-org/factory/internal/codehost"
)

const (
	// webhookSecretEnv holds the GitHub webhook's secret. It is environment
	// only, so it does not show up in process listings.
	webhookSecretEnv = "FACTORY_GITHUB_WEBHOOK_SECRET"
	// jiraWebhookSecretEnv holds the Jira webhook's secret. Environment only.
	jiraWebhookSecretEnv = "FACTORY_JIRA_WEBHOOK_SECRET"
)

type jiraFlags struct {
	projects, baseURL                   *string
	repoSource, repoField, repoPrefix   *string
	repoOrg                             *string
	readyStatus, reviewStatus           *string
	blockedStatus, flagField, statusMap *string
}

func addJiraFlags(fs *flag.FlagSet) jiraFlags {
	return jiraFlags{
		projects:      fs.String("jira-projects", "", "comma-separated Jira project `keys` the factory tracks, such as FAC,ENG (required with "+jiraWebhookSecretEnv+")"),
		baseURL:       fs.String("jira-base-url", "", "Jira site base `URL` for issue browse links (<url>/browse/<KEY>); empty derives it from issue.self"),
		repoSource:    fs.String("jira-repo-source", jira.DefaultRepoSource, "where Jira issues name target repositories: components, labels or custom_field"),
		repoField:     fs.String("jira-repo-field", "", "Jira custom field `ID` for target repositories (required with --jira-repo-source=custom_field)"),
		repoPrefix:    fs.String("jira-repo-prefix", "", "optional `prefix` stripped from Jira repository labels or components, such as repo:; when set, only matching entries count"),
		repoOrg:       fs.String("jira-repo-org", "", "optional default repository `owner` prepended as <owner>/<name> to repository values with no /"),
		readyStatus:   fs.String("jira-ready-status", jira.DefaultReadyStatus, "Jira status `name` mapped to ready"),
		reviewStatus:  fs.String("jira-review-status", jira.DefaultReviewStatus, "Jira status `name` mapped to in_review"),
		blockedStatus: fs.String("jira-blocked-status", jira.DefaultBlockedStatus, "Jira status `name` mapped to blocked"),
		flagField:     fs.String("jira-flag-field", jira.DefaultFlagField, "Jira custom field `ID` for the Flagged / Impediment field"),
		statusMap:     fs.String("jira-status-map", "", "comma-separated `status=state` overrides for Jira statuses, such as Triage=design,QA=in_review"),
	}
}

func (f jiraFlags) config(secret string) (jira.Config, bool, error) {
	if err := jira.ValidateRepoSource(*f.repoSource, *f.repoField); err != nil {
		if *f.repoSource == jira.RepoSourceCustomField && strings.TrimSpace(*f.repoField) == "" {
			return jira.Config{}, false, fmt.Errorf("--jira-repo-source=%s requires --jira-repo-field, the Jira custom field ID", jira.RepoSourceCustomField)
		}
		return jira.Config{}, false, fmt.Errorf("--jira-repo-source: %w", err)
	}
	statusMap, err := jira.ParseStatusMap(*f.statusMap)
	if err != nil {
		return jira.Config{}, false, fmt.Errorf("--jira-status-map: %w", err)
	}
	if *f.baseURL != "" {
		u, err := url.Parse(*f.baseURL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return jira.Config{}, false, fmt.Errorf("--jira-base-url %q: use the scheme and host of your Jira site, such as https://example.atlassian.net", *f.baseURL)
		}
	}
	if secret == "" {
		return jira.Config{}, false, nil
	}
	projects := splitList(*f.projects)
	if len(projects) == 0 {
		return jira.Config{}, false, fmt.Errorf("%s is set but --jira-projects is empty: list the Jira project keys whose webhooks the factory takes, such as --jira-projects FAC", jiraWebhookSecretEnv)
	}
	return jira.Config{
		Secret:        []byte(secret),
		Projects:      projects,
		BaseURL:       *f.baseURL,
		RepoSource:    *f.repoSource,
		RepoField:     *f.repoField,
		RepoPrefix:    *f.repoPrefix,
		DefaultOrg:    *f.repoOrg,
		StatusMap:     statusMap,
		ReadyStatus:   *f.readyStatus,
		ReviewStatus:  *f.reviewStatus,
		BlockedStatus: *f.blockedStatus,
		FlagField:     *f.flagField,
	}, true, nil
}

// inputAdapters returns the input adapters POST /webhooks/{source} serves:
// the GitHub and Jira ones when their secrets are set, each requiring its
// allowlist (--github-webhook-orgs / --jira-projects).
// The GitHub allowlist alone is not an error: it also limits the repos of work
// enqueued through the API (#18).
func inputAdapters(ghSecret string, owners []string, labelPrefix, jiraSecret string, jf jiraFlags, logger *slog.Logger) ([]adapters.Adapter, error) {
	var out []adapters.Adapter
	if ghSecret != "" {
		if len(owners) == 0 {
			return nil, fmt.Errorf("%s is set but --github-webhook-orgs is empty: list the repository owners whose webhooks the factory takes, such as --github-webhook-orgs autobutler-org", webhookSecretEnv)
		}
		out = append(out, github.New(github.Config{Secret: []byte(ghSecret), Orgs: owners, LabelPrefix: labelPrefix}))
	}
	jiraCfg, jiraOn, err := jf.config(jiraSecret)
	if err != nil {
		return nil, err
	}
	if jiraOn {
		jiraCfg.Logger = logger
		out = append(out, jira.New(jiraCfg))
	}
	return out, nil
}

// referenceResolvers returns the adapters that read an item enqueued by
// reference: the GitHub one when a GitHub App is configured, which reads an
// issue with a token that can only read that repository's issues. owners,
// when set, are the only owners whose issues it reads.
func referenceResolvers(app *codehost.TokenMinter, owners []string, apiURL string) []adapters.Resolver {
	if app == nil {
		return nil
	}
	token := func(ctx context.Context, repo string) (string, error) {
		t, err := app.MintIssueReader(ctx, repo)
		return t.Token, err
	}
	return []adapters.Resolver{github.New(github.Config{Orgs: owners, API: apiURL, Token: token})}
}
