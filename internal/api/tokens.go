package api

import (
	"fmt"
	"net/http"
	"time"

	"github.com/autobutler-org/factory/internal/auth"
	"github.com/autobutler-org/factory/internal/work"
)

// createToken is POST /api/v1/tokens: an admin creates an API token with a
// role or scopes. The reply carries the token once; the server keeps only
// its hash.
func (h handlers) createToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name      string     `json:"name"`
		Role      string     `json:"role"`
		Scopes    []string   `json:"scopes"`
		Sources   []string   `json:"sources"`
		Repos     []string   `json:"repos"`
		ExpiresAt *time.Time `json:"expires_at"`
	}
	if err := decode(r, &req); err != nil {
		h.fail(w, r, err)
		return
	}
	scopes, err := auth.Resolve(req.Role, req.Scopes)
	if err != nil {
		h.fail(w, r, fmt.Errorf("%w: %w", work.ErrInvalid, err))
		return
	}
	by := caller(r).Name
	tok, secret, err := h.cfg.Work.CreateToken(r.Context(), work.TokenInput{
		Name: req.Name, Scopes: scopes, Sources: req.Sources, Repos: req.Repos, ExpiresAt: req.ExpiresAt, CreatedBy: by,
	})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.cfg.Logger.InfoContext(r.Context(), "API token created", "name", tok.Name, "scopes", tok.Scopes, "sources", tok.Sources, "repos", tok.Repos, "expires_at", tok.ExpiresAt, "by", by)
	writeJSON(w, http.StatusCreated, struct {
		work.APIToken
		Token string `json:"token"`
	}{tok, secret})
}

// listTokens is GET /api/v1/tokens: every token, without its secret.
func (h handlers) listTokens(w http.ResponseWriter, r *http.Request) {
	tokens, err := h.cfg.Work.Tokens(r.Context())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tokens": tokens})
}

// revokeToken is DELETE /api/v1/tokens/{name}. The row stays, revoked.
func (h handlers) revokeToken(w http.ResponseWriter, r *http.Request) {
	tok, err := h.cfg.Work.RevokeToken(r.Context(), r.PathValue("name"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.cfg.Logger.InfoContext(r.Context(), "API token revoked", "name", tok.Name, "by", caller(r).Name)
	writeJSON(w, http.StatusOK, tok)
}
