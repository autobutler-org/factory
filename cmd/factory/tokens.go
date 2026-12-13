package main

import (
	"context"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/autobutler-org/factory/internal/apiclient"
	"github.com/autobutler-org/factory/internal/auth"
	"github.com/autobutler-org/factory/internal/work"
)

// listTokens is the next step when a token is not found.
const listTokens = "Run 'factory tokens list' to see the tokens."

func tokensCreateCommand() command {
	return command{
		name:    "tokens create",
		args:    "<name>",
		summary: "Create an API token for a person or script (admin).",
		about: `Create an API token with a role or with scopes, and print it on stdout.
The token is shown only this once: the server keeps its hash. Give it to its
holder as FACTORY_API_TOKEN, or as "Authorization: Bearer <token>".

Roles: viewer (work:read), operator (work:read, work:enqueue, work:write),
admin (every scope). Names are never reused, even after a revoke.`,
		env: clientEnv,
		setup: func(fs *flag.FlagSet) runner {
			cf := addClientFlags(fs)
			role := fs.String("role", "", "the token's `role`: "+roleList())
			scopes := fs.String("scopes", "", "the token's `scopes`, comma-separated, instead of a role: "+scopeList())
			sources := fs.String("sources", "", "limit enqueue and delivery writes to these `sources`, comma-separated; unset allows any source")
			repos := fs.String("repos", "", "limit enqueue and delivery writes to these `repositories` (owner/name), comma-separated; unset allows any repository")
			expiresIn := fs.Duration("expires-in", 0, "expire the token after this `duration`, such as 720h; it never expires when unset")
			return func(ctx context.Context, args []string, s streams) int {
				const name = "tokens create"
				var scopeNames []string
				if *scopes != "" {
					scopeNames = strings.Split(*scopes, ",")
				}
				if _, err := auth.Resolve(*role, scopeNames); err != nil {
					return usageError(s, name, strings.TrimPrefix(err.Error(), auth.ErrInvalid.Error()+": "))
				}
				sourceNames, err := parseCommaList(*sources, "--sources")
				if err != nil {
					return usageError(s, name, err.Error())
				}
				repoNames, err := parseCommaList(*repos, "--repos")
				if err != nil {
					return usageError(s, name, err.Error())
				}
				for _, r := range repoNames {
					owner, repoName, ok := strings.Cut(r, "/")
					if !ok || owner == "" || repoName == "" || strings.Contains(repoName, "/") || strings.ContainsAny(r, " \t\n\r") {
						return usageError(s, name, fmt.Sprintf("--repos entry %q must be owner/name", r))
					}
				}
				in := apiclient.NewToken{Name: args[0], Role: *role, Scopes: scopeNames, Sources: sourceNames, Repos: repoNames}
				switch {
				case *expiresIn < 0:
					return usageError(s, name, fmt.Sprintf("--expires-in %s is negative; use a duration such as 720h", *expiresIn))
				case *expiresIn > 0:
					at := time.Now().Add(*expiresIn).UTC()
					in.ExpiresAt = &at
				}
				c, code := cf.connect(ctx, s, name)
				if c == nil {
					return code
				}
				tok, err := c.CreateToken(ctx, in)
				if err != nil {
					return c.fail(s, err, olderServer)
				}
				if c.json {
					return printJSON(s, tok)
				}
				fmt.Fprintln(s.out, tok.Token)
				fmt.Fprintf(s.err, "Created token %s with %s%s, %s. This is the only time it is shown: store it now.\n",
					tok.Name, strings.Join(tok.Scopes, ", "), tokenLimitsSummary(tok.APIToken), expiry(tok.APIToken))
				return 0
			}
		},
	}
}

func tokensListCommand() command {
	return command{
		name:    "tokens list",
		summary: "List the API tokens, revoked and expired ones included (admin).",
		about:   "List the API tokens by name, revoked and expired ones included. Their secrets are never shown again.",
		env:     clientEnv,
		setup: func(fs *flag.FlagSet) runner {
			cf := addClientFlags(fs)
			return func(ctx context.Context, _ []string, s streams) int {
				c, code := cf.connect(ctx, s, "tokens list")
				if c == nil {
					return code
				}
				tokens, err := c.Tokens(ctx)
				if err != nil {
					return c.fail(s, err, olderServer)
				}
				if c.json {
					return printJSON(s, map[string]any{"tokens": tokens})
				}
				if len(tokens) == 0 {
					fmt.Fprintln(s.out, "No API tokens. Create one with 'factory tokens create <name> --role viewer'.")
					return 0
				}
				t := newTable(s.out)
				fmt.Fprintln(t, "NAME\tSCOPES\tSOURCES\tREPOS\tSTATE\tCREATED\tBY")
				for _, tok := range tokens {
					fmt.Fprintf(t, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
						tok.Name, strings.Join(tok.Scopes, ","), joinOrDash(tok.Sources), joinOrDash(tok.Repos),
						tokenState(tok), when(tok.CreatedAt), tok.CreatedBy)
				}
				_ = t.Flush()
				return 0
			}
		},
	}
}

func tokensRevokeCommand() command {
	return command{
		name:    "tokens revoke",
		args:    "<name>",
		summary: "Revoke an API token at once (admin).",
		about:   "Revoke an API token. The server refuses it from the next request on; the name stays taken.",
		env:     clientEnv,
		setup: func(fs *flag.FlagSet) runner {
			cf := addClientFlags(fs)
			return func(ctx context.Context, args []string, s streams) int {
				c, code := cf.connect(ctx, s, "tokens revoke")
				if c == nil {
					return code
				}
				tok, err := c.RevokeToken(ctx, args[0])
				if err != nil {
					return c.fail(s, err, listTokens)
				}
				if c.json {
					return printJSON(s, tok)
				}
				fmt.Fprintf(s.out, "Revoked token %s.\n", tok.Name)
				return 0
			}
		},
	}
}

// tokenState is active, revoked at, or expired at.
func tokenState(t work.APIToken) string {
	switch {
	case t.RevokedAt != nil:
		return "revoked " + when(*t.RevokedAt)
	case t.ExpiresAt != nil && !time.Now().Before(*t.ExpiresAt):
		return "expired " + when(*t.ExpiresAt)
	}
	return "active, " + expiry(t)
}

func expiry(t work.APIToken) string {
	if t.ExpiresAt == nil {
		return "never expires"
	}
	return "expires " + when(*t.ExpiresAt)
}

func roleList() string {
	out := make([]string, 0, len(auth.Roles()))
	for _, r := range auth.Roles() {
		out = append(out, string(r))
	}
	return strings.Join(out, ", ")
}

func scopeList() string {
	out := make([]string, 0, len(auth.Scopes()))
	for _, sc := range auth.Scopes() {
		out = append(out, string(sc))
	}
	return strings.Join(out, ", ")
}

func parseCommaList(raw, flagName string) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		v := strings.TrimSpace(p)
		if v == "" {
			return nil, fmt.Errorf("%s must not contain an empty entry", flagName)
		}
		out = append(out, v)
	}
	return out, nil
}

func tokenLimitsSummary(t work.APIToken) string {
	var parts []string
	if len(t.Sources) > 0 {
		parts = append(parts, "sources "+strings.Join(t.Sources, ", "))
	}
	if len(t.Repos) > 0 {
		parts = append(parts, "repos "+strings.Join(t.Repos, ", "))
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, "; ") + ")"
}

func joinOrDash(values []string) string {
	if len(values) == 0 {
		return "-"
	}
	return strings.Join(values, ",")
}
