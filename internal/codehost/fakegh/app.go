package fakegh

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

// InstallationID is the one installation of the App the fake answers for.
const InstallationID = 1

// TrustApp makes the fake answer the GitHub App calls that mint installation
// tokens, authenticated by an RS256 JWT that key verifies: GET
// /repos/{repo}/installation, GET /app/installations and POST
// /app/installations/{id}/access_tokens. Each minted token is accepted for an
// hour, as GitHub's are.
func (s *Server) TrustApp(key *rsa.PublicKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appKey = key
}

// appCall answers an App call and reports whether r was one. It holds s.mu.
func (s *Server) appCall(w http.ResponseWriter, r *http.Request, jwt string) bool {
	path := r.URL.Path
	isApp := (r.Method == http.MethodGet && (path == "/repos/"+s.repo+"/installation" || path == "/app/installations")) ||
		(r.Method == http.MethodPost && strings.HasPrefix(path, "/app/installations/") && strings.HasSuffix(path, "/access_tokens"))
	if !isApp {
		return false
	}
	if err := verifyJWT(s.appKey, jwt, time.Now()); err != nil {
		s.calls = append(s.calls, "401 "+r.Method+" "+path)
		writeError(w, http.StatusUnauthorized, "A JSON web token could not be decoded: "+err.Error(), "https://docs.github.com/rest")
		return true
	}
	s.calls = append(s.calls, r.Method+" "+path)
	switch {
	case path == "/app/installations":
		writeJSON(w, http.StatusOK, []map[string]any{{"id": InstallationID}})
	case r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"id": InstallationID})
	case path != "/app/installations/1/access_tokens":
		writeError(w, http.StatusNotFound, "Not Found", "https://docs.github.com/rest/apps/apps#create-an-installation-access-token-for-an-app")
	default:
		b := make([]byte, 18)
		_, _ = rand.Read(b)
		token, expires := "ghs_"+hex.EncodeToString(b), time.Now().Add(time.Hour).UTC().Truncate(time.Second)
		s.tokens[token] = expires
		writeJSON(w, http.StatusCreated, map[string]any{"token": token, "expires_at": expires.Format(time.RFC3339)})
	}
	return true
}

// verifyJWT checks an RS256 JWT's signature with key and that it has not
// expired.
func verifyJWT(key *rsa.PublicKey, jwt string, now time.Time) error {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return errors.New("not a JWT")
	}
	enc := base64.RawURLEncoding
	sig, err := enc.DecodeString(parts[2])
	if err != nil {
		return errors.New("bad signature encoding")
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig) != nil {
		return errors.New("signature does not verify with the App's key")
	}
	payload, err := enc.DecodeString(parts[1])
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err != nil || json.Unmarshal(payload, &claims) != nil {
		return errors.New("bad claims")
	}
	if now.Unix() >= claims.Exp {
		return errors.New("expired")
	}
	return nil
}
