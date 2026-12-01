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
func inputAdapters(secret, orgs, labelPrefix string) ([]adapters.Adapter, error) {
	owners := splitList(orgs)
	switch {
	case secret == "" && len(owners) > 0:
		return nil, fmt.Errorf("--github-webhook-orgs is set but %s is not: set the GitHub webhook's secret in %s, or unset --github-webhook-orgs", webhookSecretEnv, webhookSecretEnv)
	case secret == "":
		return nil, nil
	case len(owners) == 0:
		return nil, fmt.Errorf("%s is set but --github-webhook-orgs is empty: list the repository owners whose webhooks the factory takes, such as --github-webhook-orgs autobutler-org", webhookSecretEnv)
	}
	return []adapters.Adapter{github.New(github.Config{Secret: []byte(secret), Orgs: owners, LabelPrefix: labelPrefix})}, nil
}
