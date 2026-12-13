package work

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/autobutler-org/factory/internal/auth"
	"github.com/autobutler-org/factory/internal/db"
	"github.com/jackc/pgx/v5/pgconn"
)

// TokenPrefix starts every API token, so a bearer token can be told apart
// from a worker credential, the shared token and a ServiceAccount token.
const TokenPrefix = "fat_"

// tokenShape is TokenPrefix and two rand.Text() strings: 52 base32
// characters, 260 random bits.
var tokenShape = regexp.MustCompile(`^fat_[A-Z2-7]{52}$`)

var tokenName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// Errors for an API token the server refuses. An unknown one is ErrNotFound.
var (
	ErrTokenMalformed = errors.New("not an API token: one is " + TokenPrefix + " and 52 letters and digits, as factory tokens create printed it")
	ErrTokenRevoked   = errors.New("this API token was revoked")
	ErrTokenExpired   = errors.New("this API token has expired")
)

// APIToken is an API token as an admin sees it: never the token or its hash.
type APIToken struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Scopes    []string   `json:"scopes"`
	Sources   []string   `json:"sources"`
	Repos     []string   `json:"repos"`
	CreatedBy string     `json:"created_by"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at"`
	RevokedAt *time.Time `json:"revoked_at"`
}

func tokenView(t db.ApiToken) APIToken {
	sources := t.Sources
	if len(sources) == 0 {
		sources = []string{}
	}
	repos := t.Repos
	if len(repos) == 0 {
		repos = []string{}
	}
	return APIToken{
		ID: t.ID, Name: t.Name, Scopes: t.Scopes, Sources: sources, Repos: repos, CreatedBy: t.CreatedBy,
		CreatedAt: t.CreatedAt, ExpiresAt: t.ExpiresAt, RevokedAt: t.RevokedAt,
	}
}

// TokenInput is a token to create.
type TokenInput struct {
	// Name is unique forever, revoked tokens included: lowercase letters,
	// digits, '.', '_' and '-', at most 63.
	Name   string
	Scopes []auth.Scope
	// Sources, when non-empty, limits which item or event sources this token
	// may enqueue or record.
	Sources []string
	// Repos, when non-empty, limits which repositories (owner/name) this
	// token may enqueue or record against.
	Repos []string
	// ExpiresAt, when set, is in the future. Nil never expires.
	ExpiresAt *time.Time
	// CreatedBy is the principal creating it.
	CreatedBy string
}

// CreateToken creates an API token and returns it with the token itself,
// which is returned only here and stored only as its SHA-256.
func (s *Service) CreateToken(ctx context.Context, in TokenInput) (APIToken, string, error) {
	if !tokenName.MatchString(in.Name) {
		return APIToken{}, "", fmt.Errorf("%w: token name %q: use lowercase letters, digits, '.', '_' and '-', at most 63, starting with a letter or digit", ErrInvalid, in.Name)
	}
	if len(in.Scopes) == 0 {
		return APIToken{}, "", fmt.Errorf("%w: a token needs at least one scope", ErrInvalid)
	}
	scopes := make([]string, len(in.Scopes))
	for i, sc := range in.Scopes {
		if !slices.Contains(auth.Scopes(), sc) {
			return APIToken{}, "", fmt.Errorf("%w: scope %q does not exist", ErrInvalid, sc)
		}
		scopes[i] = string(sc)
	}
	sources, err := normalizeTokenSources(in.Sources)
	if err != nil {
		return APIToken{}, "", err
	}
	repos, err := normalizeTokenRepos(in.Repos)
	if err != nil {
		return APIToken{}, "", err
	}
	if in.ExpiresAt != nil && !in.ExpiresAt.After(time.Now()) {
		return APIToken{}, "", fmt.Errorf("%w: the expiry %s is not in the future", ErrInvalid, in.ExpiresAt.UTC().Format(time.RFC3339))
	}
	if in.CreatedBy == "" {
		return APIToken{}, "", fmt.Errorf("%w: a token needs its creator", ErrInvalid)
	}
	secret := TokenPrefix + rand.Text() + rand.Text()
	hash := sha256.Sum256([]byte(secret))
	row, err := db.New(s.pool).CreateAPIToken(ctx, db.CreateAPITokenParams{
		Name: in.Name, Scopes: scopes, Sources: sources, Repos: repos, TokenHash: hash[:], CreatedBy: in.CreatedBy, ExpiresAt: in.ExpiresAt,
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "api_tokens_name_key" {
		return APIToken{}, "", fmt.Errorf("%w: a token named %q exists; names are not reused, even after a revoke, so pick another", ErrInvalid, in.Name)
	}
	if err != nil {
		return APIToken{}, "", fmt.Errorf("create the token: %w", err)
	}
	return tokenView(row), secret, nil
}

func normalizeTokenSources(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return []string{}, nil
	}
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		s := strings.TrimSpace(entry)
		if s == "" {
			return nil, fmt.Errorf("%w: sources must not contain an empty entry", ErrInvalid)
		}
		out = append(out, s)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func normalizeTokenRepos(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return []string{}, nil
	}
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		r := strings.TrimSpace(entry)
		owner, name, ok := strings.Cut(r, "/")
		if !ok || owner == "" || name == "" || strings.Contains(name, "/") || strings.ContainsAny(r, " \t\n\r") {
			return nil, fmt.Errorf("%w: repo %q must be owner/name", ErrInvalid, entry)
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b string) int {
		if c := cmp.Compare(strings.ToLower(a), strings.ToLower(b)); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	return slices.CompactFunc(out, strings.EqualFold), nil
}

// TokenPrincipal returns the principal an API token authenticates, named
// token:<name>. It refuses a token that is malformed (ErrTokenMalformed),
// unknown (ErrNotFound), revoked or expired. The token is looked up by its
// hash, so no comparison of the secret itself is timed.
func (s *Service) TokenPrincipal(ctx context.Context, token string) (auth.Principal, error) {
	if !tokenShape.MatchString(token) {
		return auth.Principal{}, ErrTokenMalformed
	}
	hash := sha256.Sum256([]byte(token))
	row, err := db.New(s.pool).APITokenByHash(ctx, hash[:])
	if err != nil {
		return auth.Principal{}, notFound(err, "API token")
	}
	switch {
	case row.RevokedAt != nil:
		return auth.Principal{}, fmt.Errorf("%w: %s, at %s", ErrTokenRevoked, row.Name, row.RevokedAt.UTC().Format(time.RFC3339))
	case row.ExpiresAt != nil && !time.Now().Before(*row.ExpiresAt):
		return auth.Principal{}, fmt.Errorf("%w: %s, at %s", ErrTokenExpired, row.Name, row.ExpiresAt.UTC().Format(time.RFC3339))
	}
	scopes := make([]auth.Scope, len(row.Scopes))
	for i, sc := range row.Scopes {
		scopes[i] = auth.Scope(sc)
	}
	return auth.Principal{Name: "token:" + row.Name, Scopes: scopes, Sources: row.Sources, Repos: row.Repos}, nil
}

// Tokens lists every API token by name, revoked and expired ones included.
func (s *Service) Tokens(ctx context.Context) ([]APIToken, error) {
	rows, err := db.New(s.pool).ListAPITokens(ctx)
	if err != nil {
		return nil, fmt.Errorf("list API tokens: %w", err)
	}
	out := make([]APIToken, len(rows))
	for i, r := range rows {
		out[i] = tokenView(r)
	}
	return out, nil
}

// RevokeToken revokes the token named name. Revoking it again keeps the
// first revocation time.
func (s *Service) RevokeToken(ctx context.Context, name string) (APIToken, error) {
	row, err := db.New(s.pool).RevokeAPIToken(ctx, name)
	if err != nil {
		return APIToken{}, notFound(err, "API token "+name)
	}
	return tokenView(row), nil
}
