package main

import (
	"context"
	"fmt"

	"github.com/autobutler-org/factory/internal/adapters"
	"github.com/autobutler-org/factory/internal/adapters/github"
	"github.com/autobutler-org/factory/internal/codehost"
)

// webhookSecretEnv holds the GitHub webhook's secret. It is environment
// only, so it does not show up in process listings.
const webhookSecretEnv = "FACTORY_GITHUB_WEBHOOK_SECRET"

// inputAdapters returns the input adapters POST /webhooks/{source} serves:
// the GitHub one when its secret is set, which then needs its allowlist.
// The allowlist alone is not an error: it also limits the repos of work
// enqueued through the API (#18).
func inputAdapters(secret string, owners []string, labelPrefix string) ([]adapters.Adapter, error) {
	switch {
	case secret == "":
		return nil, nil
	case len(owners) == 0:
		return nil, fmt.Errorf("%s is set but --github-webhook-orgs is empty: list the repository owners whose webhooks the factory takes, such as --github-webhook-orgs autobutler-org", webhookSecretEnv)
	}
	return []adapters.Adapter{github.New(github.Config{Secret: []byte(secret), Orgs: owners, LabelPrefix: labelPrefix})}, nil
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
