package main

import (
	"fmt"

	"github.com/autobutler-org/factory/internal/adapters"
	"github.com/autobutler-org/factory/internal/adapters/github"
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
