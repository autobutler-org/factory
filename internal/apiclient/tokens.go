package apiclient

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"github.com/autobutler-org/factory/internal/work"
)

// NewToken is the token to create: a role or scopes, optional source and
// repository limits, and an optional expiry.
type NewToken struct {
	Name      string     `json:"name"`
	Role      string     `json:"role,omitempty"`
	Scopes    []string   `json:"scopes,omitempty"`
	Sources   []string   `json:"sources,omitempty"`
	Repos     []string   `json:"repos,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// CreatedToken is the reply to a create: the token's row and the token
// itself, which the server shows only this once.
type CreatedToken struct {
	work.APIToken
	Token string `json:"token"`
}

// CreateToken creates an API token. It needs the admin scope.
func (c *Client) CreateToken(ctx context.Context, in NewToken) (CreatedToken, error) {
	var out CreatedToken
	_, err := c.Call(ctx, http.MethodPost, "/api/v1/tokens", nil, in, &out)
	return out, err
}

// Tokens lists every API token, without their secrets.
func (c *Client) Tokens(ctx context.Context) ([]work.APIToken, error) {
	var out struct {
		Tokens []work.APIToken `json:"tokens"`
	}
	err := c.get(ctx, "/api/v1/tokens", &out)
	return out.Tokens, err
}

// RevokeToken revokes the token named name.
func (c *Client) RevokeToken(ctx context.Context, name string) (work.APIToken, error) {
	var out work.APIToken
	_, err := c.Call(ctx, http.MethodDelete, "/api/v1/tokens/"+url.PathEscape(name), nil, nil, &out)
	return out, err
}
