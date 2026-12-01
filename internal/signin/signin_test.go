package signin_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/auth"
	"github.com/autobutler-org/factory/internal/signin"
	"github.com/autobutler-org/factory/internal/signin/signintest"
)

const redirect = "https://factory.test/auth/callback"

func provider(t *testing.T, groups ...string) (*signin.Provider, *signintest.Issuer) {
	t.Helper()
	is := signintest.New(t, "factory", "client-secret", groups...)
	p, err := signin.New(context.Background(), signin.Config{
		Issuer: is.URL, ClientID: "factory", ClientSecret: "client-secret", RedirectURL: redirect,
		Roles: map[string]auth.Role{"factory-admins": auth.Admin, "factory-viewers": auth.Viewer},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p, is
}

func TestSignIn(t *testing.T) {
	p, is := provider(t, "factory-viewers", "factory-admins", "unrelated")
	a, authURL := p.Start()
	code, state := is.Authorize(t, authURL)
	if state != a.State || a.Nonce == "" || a.Verifier == "" {
		t.Fatalf("attempt %+v, state sent %q", a, state)
	}
	person, err := p.Finish(context.Background(), code, a)
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if person.Subject != "alice" || person.Name != "alice@example.com" || person.Role != auth.Admin {
		t.Errorf("person = %+v, want alice, admin (the highest of her roles)", person)
	}
}

// TestSignInRefusals covers each way an ID token or attempt is refused.
func TestSignInRefusals(t *testing.T) {
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		claims  func(map[string]any)
		key     *rsa.PrivateKey
		attempt func(signin.Attempt) signin.Attempt
		groups  []string
		want    error
	}{
		{name: "expired", claims: func(c map[string]any) { c["exp"] = time.Now().Add(-time.Minute).Unix() }, want: signin.ErrRefused},
		{name: "wrong issuer", claims: func(c map[string]any) { c["iss"] = "https://evil.test" }, want: signin.ErrRefused},
		{name: "wrong audience", claims: func(c map[string]any) { c["aud"] = "someone-else" }, want: signin.ErrRefused},
		{name: "bad signature", key: other, want: signin.ErrRefused},
		{name: "nonce mismatch", claims: func(c map[string]any) { c["nonce"] = "replayed" }, want: signin.ErrRefused},
		{name: "no nonce", claims: func(c map[string]any) { delete(c, "nonce") }, want: signin.ErrRefused},
		{name: "wrong PKCE verifier", attempt: func(a signin.Attempt) signin.Attempt {
			a.Verifier = "wrong-verifier-wrong-verifier-wrong-verifier-1"
			return a
		}, want: signin.ErrRefused},
		{name: "no subject", claims: func(c map[string]any) { delete(c, "sub") }, want: signin.ErrRefused},
		{name: "no mapped group", groups: []string{"unrelated"}, want: signin.ErrNoRole},
		{name: "no groups", groups: []string{}, want: signin.ErrNoRole},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			groups := tt.groups
			if groups == nil {
				groups = []string{"factory-viewers"}
			}
			p, is := provider(t, groups...)
			is.SetClaims(tt.claims)
			if tt.key != nil {
				is.SignWith(tt.key)
			}
			a, authURL := p.Start()
			code, _ := is.Authorize(t, authURL)
			if tt.attempt != nil {
				a = tt.attempt(a)
			}
			if person, err := p.Finish(context.Background(), code, a); !errors.Is(err, tt.want) {
				t.Errorf("Finish = %+v, %v; want %v", person, err, tt.want)
			}
		})
	}
}

func TestStartIsFreshEachTime(t *testing.T) {
	p, _ := provider(t)
	a, _ := p.Start()
	b, _ := p.Start()
	if a.State == b.State || a.Nonce == b.Nonce || a.Verifier == b.Verifier {
		t.Errorf("two attempts share a value: %+v %+v", a, b)
	}
}

func TestNewRefusesAnUnreachableIssuer(t *testing.T) {
	_, err := signin.New(context.Background(), signin.Config{
		Issuer: "http://127.0.0.1:1", ClientID: "c", ClientSecret: "s", RedirectURL: redirect,
		Roles: map[string]auth.Role{"g": auth.Viewer},
	})
	if err == nil {
		t.Fatal("New with an unreachable issuer succeeded")
	}
}

func TestParseRoles(t *testing.T) {
	tests := []struct {
		in      string
		want    map[string]auth.Role
		wantErr bool
	}{
		{in: "factory-admins=admin, devs=operator", want: map[string]auth.Role{"factory-admins": auth.Admin, "devs": auth.Operator}},
		{in: "", wantErr: true},
		{in: "devs", wantErr: true},
		{in: "devs=root", wantErr: true},
		{in: "=admin", wantErr: true},
		{in: "devs=admin,devs=viewer", wantErr: true},
	}
	for _, tt := range tests {
		got, err := signin.ParseRoles(tt.in)
		if (err != nil) != tt.wantErr || len(got) != len(tt.want) {
			t.Errorf("ParseRoles(%q) = %v, %v", tt.in, got, err)
			continue
		}
		for g, r := range tt.want {
			if got[g] != r {
				t.Errorf("ParseRoles(%q)[%s] = %s, want %s", tt.in, g, got[g], r)
			}
		}
	}
}

func TestLimiter(t *testing.T) {
	l := signin.NewLimiter(2)
	now := time.Now()
	got := []bool{l.Allow("a", now), l.Allow("a", now), l.Allow("a", now)}
	if !got[0] || !got[1] || got[2] {
		t.Errorf("three attempts in a minute with a limit of two: %v", got)
	}
	if !l.Allow("b", now) {
		t.Error("another address shares the budget")
	}
	if !l.Allow("a", now.Add(time.Minute)) {
		t.Error("a new minute did not reset the budget")
	}
}
