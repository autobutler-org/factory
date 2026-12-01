// Package signintest is a fake OpenID Connect issuer for tests: discovery,
// a JWKS with its own RSA key, and a token endpoint that checks the client
// secret and the PKCE verifier and returns an ID token the test can bend
// (claims, signing key). It has no authorization page: Authorize plays the
// person approving the request and returns the code.
package signintest

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"golang.org/x/oauth2"
)

// Issuer is a running fake issuer.
type Issuer struct {
	URL                    string
	ClientID, ClientSecret string
	// Key signs ID tokens and is the one key in the JWKS.
	Key *rsa.PrivateKey

	mu sync.Mutex
	// Claims, when set, changes the claims of the next ID tokens.
	claims func(map[string]any)
	// signWith, when set, signs ID tokens with this key instead of Key.
	signWith *rsa.PrivateKey
	groups   []string
	codes    map[string]grant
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
	is := &Issuer{ClientID: clientID, ClientSecret: clientSecret, Key: key, groups: groups, codes: map[string]grant{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"issuer": is.URL, "authorization_endpoint": is.URL + "/authorize", "token_endpoint": is.URL + "/token",
			"jwks_uri": is.URL + "/keys", "response_types_supported": []string{"code"},
			"subject_types_supported": []string{"public"}, "id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("POST /token", is.token)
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
	claims, signWith := is.claims, is.signWith
	is.mu.Unlock()
	if !ok || oauth2.S256ChallengeFromVerifier(r.FormValue("code_verifier")) != g.challenge || r.FormValue("redirect_uri") != g.redirect {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
		return
	}
	now := time.Now()
	c := map[string]any{
		"iss": is.URL, "aud": is.ClientID, "sub": "alice", "email": "alice@example.com", "groups": is.groups,
		"iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(), "nonce": g.nonce,
	}
	if claims != nil {
		claims(c)
	}
	key := is.Key
	if signWith != nil {
		key = signWith
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "k1"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	payload, _ := json.Marshal(c)
	sig, err := signer.Sign(payload)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	raw, _ := sig.CompactSerialize()
	writeJSON(w, map[string]any{"access_token": "at", "token_type": "Bearer", "expires_in": 300, "id_token": raw})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
