package fakegh_test

import (
	"crypto/rand"
	"crypto/rsa"
	"strings"
	"testing"

	"github.com/autobutler-org/factory/internal/codehost"
	"github.com/autobutler-org/factory/internal/codehost/fakegh"
)

func TestTrustAppMintsTokensTheFakeAccepts(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	s := fakegh.New(t, "o/r", "static")
	s.TrustApp(&key.PublicKey)
	minter := codehost.TokenMinter{AppID: "1", Key: key, API: s.URL}

	tok, err := minter.Mint(t.Context(), "o/r")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok.Token, "ghs_") || tok.ExpiresAt.IsZero() || !s.Accepts(tok.Token) {
		t.Errorf("minted %+v: want a ghs_ token with an expiry that the fake accepts", tok)
	}
	if n, err := minter.Installations(t.Context()); err != nil || n != 1 {
		t.Errorf("Installations = %d, %v; want 1", n, err)
	}
	if s.Accepts("ghs_unknown") {
		t.Error("an unminted token is accepted")
	}

	forged := codehost.TokenMinter{AppID: "1", Key: other, API: s.URL}
	if _, err := forged.Mint(t.Context(), "o/r"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("Mint with another key = %v, want 401", err)
	}
}
