// Package signintest is a fake OpenID Connect issuer for tests: discovery,
// a JWKS with its own RSA key, and a token endpoint that checks the client
// secret and the PKCE verifier and returns an ID token the test can bend
// (claims, signing key). It has no authorization page: Authorize plays the
// person approving the request and returns the code. For the CLI's public
// client (CLIClientID) it also has the device authorization grant, whose
// polling answers the test scripts (DeviceAnswers), and the refresh token
// grant; IDToken mints a token directly.
package signintest

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"golang.org/x/oauth2"
)

// CLIClientID is the fake issuer's public client for the device flow.
const CLIClientID = "factory-cli"

// Issuer is a running fake issuer.
type Issuer struct {
	URL                    string
	ClientID, ClientSecret string
	// DeviceExpiresIn is the expires_in, in seconds, of a device
	// authorization; 0 leaves it out.
	DeviceExpiresIn int
	// Key signs ID tokens and is the one key in the JWKS.
	Key *rsa.PrivateKey

	mu sync.Mutex
	// Claims, when set, changes the claims of the next ID tokens.
	claims func(map[string]any)
	// signWith, when set, signs ID tokens with this key instead of Key.
	signWith *rsa.PrivateKey
	groups   []string
	codes    map[string]grant
	// device are the answers to the next device code polls, in order; an
	// empty one issues the tokens. With none left, a poll is pending.
	device  []string
	refresh map[string]bool
	polls   int
}

type grant struct {
	nonce, challenge, redirect string
}

// New starts an issuer for one client. People it signs in are
// alice@example.com (subject alice) in groups.
func New(t *testing.T, clientID, clientSecret string, groups ...string) *Issuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	is := &Issuer{
		ClientID: clientID, ClientSecret: clientSecret, Key: key, groups: groups, codes: map[string]grant{},
		DeviceExpiresIn: 600, refresh: map[string]bool{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"issuer": is.URL, "authorization_endpoint": is.URL + "/authorize", "token_endpoint": is.URL + "/token",
			"jwks_uri": is.URL + "/keys", "response_types_supported": []string{"code"},
			"subject_types_supported": []string{"public"}, "id_token_signing_alg_values_supported": []string{"RS256"},
			"device_authorization_endpoint": is.URL + "/device", "scopes_supported": []string{"openid", "email", "profile", "offline_access"},
		})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("POST /token", is.token)
	mux.HandleFunc("POST /device", func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("client_id") != CLIClientID {
			oauthError(w, http.StatusUnauthorized, "invalid_client")
			return
		}
		out := map[string]any{
			"device_code": "device-code", "user_code": "ABCD-EFGH", "verification_uri": is.URL + "/activate", "interval": 1,
		}
		if is.DeviceExpiresIn > 0 {
			out["expires_in"] = is.DeviceExpiresIn
		}
		writeJSON(w, out)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	is.URL = srv.URL
	return is
}

// SetClaims changes the claims of every ID token from now on.
func (is *Issuer) SetClaims(f func(map[string]any)) {
	is.mu.Lock()
	defer is.mu.Unlock()
	is.claims = f
}

// SignWith signs every ID token from now on with key, which the JWKS does
// not have.
func (is *Issuer) SignWith(key *rsa.PrivateKey) {
	is.mu.Lock()
	defer is.mu.Unlock()
	is.signWith = key
}

// DeviceAnswers scripts the answers to the next device code polls, such as
// "authorization_pending", "slow_down", "access_denied" or "expired_token";
// "" issues the tokens. Once they run out, every poll is pending.
func (is *Issuer) DeviceAnswers(answers ...string) {
	is.mu.Lock()
	defer is.mu.Unlock()
	is.device = answers
}

// Polls counts the device code polls so far.
func (is *Issuer) Polls() int {
	is.mu.Lock()
	defer is.mu.Unlock()
	return is.polls
}

// IDToken mints an ID token for audience aud as the token endpoint would,
// with the claims bent by edit when it is not nil.
func (is *Issuer) IDToken(t *testing.T, aud string, edit func(map[string]any)) string {
	t.Helper()
	is.mu.Lock()
	claims, key := is.claimsFor(aud, "")
	is.mu.Unlock()
	if edit != nil {
		edit(claims)
	}
	raw, err := sign(key, claims)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// Authorize approves the authorization request at authURL, as the person
// would at the issuer, and returns the code and the state to send to the
// redirect URI.
func (is *Issuer) Authorize(t *testing.T, authURL string) (code, state string) {
	t.Helper()
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("client_id") != is.ClientID || q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" {
		t.Fatalf("authorization request %s: want this client, response_type code and an S256 challenge", authURL)
	}
	code = rand.Text()
	is.mu.Lock()
	defer is.mu.Unlock()
	is.codes[code] = grant{nonce: q.Get("nonce"), challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri")}
	return code, q.Get("state")
}

func (is *Issuer) token(w http.ResponseWriter, r *http.Request) {
	switch r.FormValue("grant_type") {
	case "urn:ietf:params:oauth:grant-type:device_code":
		is.deviceToken(w, r)
		return
	case "refresh_token":
		is.refreshToken(w, r)
		return
	}
	id, secret, _ := r.BasicAuth()
	if id == "" {
		id, secret = r.FormValue("client_id"), r.FormValue("client_secret")
	}
	if id != is.ClientID || secret != is.ClientSecret {
		http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
		return
	}
	is.mu.Lock()
	g, ok := is.codes[r.FormValue("code")]
	delete(is.codes, r.FormValue("code"))
	is.mu.Unlock()
	if !ok || oauth2.S256ChallengeFromVerifier(r.FormValue("code_verifier")) != g.challenge || r.FormValue("redirect_uri") != g.redirect {
		oauthError(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	is.mu.Lock()
	c, key := is.claimsFor(is.ClientID, g.nonce)
	is.mu.Unlock()
	is.issue(w, c, key, "")
}

// deviceToken answers a device code poll from the CLI's public client with
// the next scripted answer.
func (is *Issuer) deviceToken(w http.ResponseWriter, r *http.Request) {
	if r.FormValue("client_id") != CLIClientID || r.FormValue("device_code") != "device-code" {
		oauthError(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	is.mu.Lock()
	is.polls++
	answer := "authorization_pending"
	if len(is.device) > 0 {
		answer, is.device = is.device[0], is.device[1:]
	}
	c, key := is.claimsFor(CLIClientID, "")
	refresh := ""
	if answer == "" && strings.Contains(r.FormValue("scope"), "offline_access") {
		refresh = rand.Text()
		is.refresh[refresh] = true
	}
	is.mu.Unlock()
	if answer != "" {
		oauthError(w, http.StatusBadRequest, answer)
		return
	}
	is.issue(w, c, key, refresh)
}

// refreshToken trades a refresh token it issued, once, for new tokens.
func (is *Issuer) refreshToken(w http.ResponseWriter, r *http.Request) {
	is.mu.Lock()
	ok := r.FormValue("client_id") == CLIClientID && is.refresh[r.FormValue("refresh_token")]
	delete(is.refresh, r.FormValue("refresh_token"))
	c, key := is.claimsFor(CLIClientID, "")
	next := rand.Text()
	if ok {
		is.refresh[next] = true
	}
	is.mu.Unlock()
	if !ok {
		oauthError(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	is.issue(w, c, key, next)
}

// claimsFor is an ID token's claims for aud, after SetClaims, and the key
// to sign it with. The caller holds mu.
func (is *Issuer) claimsFor(aud, nonce string) (map[string]any, *rsa.PrivateKey) {
	now := time.Now()
	c := map[string]any{
		"iss": is.URL, "aud": aud, "sub": "alice", "email": "alice@example.com", "groups": is.groups,
		"iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(), "jti": rand.Text(),
	}
	if nonce != "" {
		c["nonce"] = nonce
	}
	if is.claims != nil {
		is.claims(c)
	}
	if is.signWith != nil {
		return c, is.signWith
	}
	return c, is.Key
}

func (is *Issuer) issue(w http.ResponseWriter, claims map[string]any, key *rsa.PrivateKey, refresh string) {
	raw, err := sign(key, claims)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := map[string]any{"access_token": "at", "token_type": "Bearer", "expires_in": 300, "id_token": raw}
	if refresh != "" {
		out["refresh_token"] = refresh
	}
	writeJSON(w, out)
}

func sign(key *rsa.PrivateKey, claims map[string]any) (string, error) {
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "k1"))
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	sig, err := signer.Sign(payload)
	if err != nil {
		return "", fmt.Errorf("sign: %w", err)
	}
	return sig.CompactSerialize()
}

func oauthError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
