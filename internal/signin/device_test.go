package signin_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/signin"
	"github.com/autobutler-org/factory/internal/signin/signintest"
)

func cliClient(is *signintest.Issuer) signin.CLIClient {
	return signin.CLIClient{Issuer: is.URL, ClientID: signintest.CLIClientID}
}

// TestDeviceLogin runs the device flow against the fake issuer, through
// each answer a poll can get.
func TestDeviceLogin(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		answers   []string
		expiresIn int
		want      error
		minPolls  int
	}{
		{name: "approved after pending", answers: []string{"authorization_pending", ""}, minPolls: 2},
		{name: "denied", answers: []string{"access_denied"}, want: signin.ErrDenied},
		{name: "expired code", answers: []string{"expired_token"}, want: signin.ErrCodeExpired},
		{name: "never approved", expiresIn: 2, want: signin.ErrCodeExpired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			is := signintest.New(t, "factory", "client-secret", "factory-admins")
			if tt.expiresIn > 0 {
				is.DeviceExpiresIn = tt.expiresIn
			}
			is.DeviceAnswers(tt.answers...)
			var shown signin.DeviceCode
			l, err := signin.DeviceLogin(context.Background(), cliClient(is), func(c signin.DeviceCode) { shown = c })
			if shown.UserCode != "ABCD-EFGH" || !strings.HasPrefix(shown.VerificationURI, is.URL) {
				t.Errorf("shown %+v, want the user code and verification URI", shown)
			}
			if !errors.Is(err, tt.want) {
				t.Fatalf("DeviceLogin: %v, want %v", err, tt.want)
			}
			if tt.want != nil {
				return
			}
			if is.Polls() < tt.minPolls {
				t.Errorf("%d polls, want at least %d", is.Polls(), tt.minPolls)
			}
			if l.IDToken == "" || l.RefreshToken == "" || l.Name != "alice@example.com" || l.Issuer != is.URL ||
				l.ClientID != signintest.CLIClientID || time.Until(l.Expiry) < time.Minute {
				t.Errorf("login %+v, want alice's ID and refresh tokens, valid for minutes", redact(l))
			}
		})
	}
}

func TestDeviceLoginSlowDownWaitsLonger(t *testing.T) {
	t.Parallel()
	is := signintest.New(t, "factory", "client-secret", "factory-admins")
	is.DeviceAnswers("slow_down", "")
	start := time.Now()
	if _, err := signin.DeviceLogin(context.Background(), cliClient(is), func(signin.DeviceCode) {}); err != nil {
		t.Fatal(err)
	}
	// The interval is 1s; slow_down adds 5s before the second poll.
	if d := time.Since(start); d < 6*time.Second {
		t.Errorf("finished in %s; slow_down should have added 5s to the interval", d)
	}
}

func TestDeviceLoginCanceled(t *testing.T) {
	t.Parallel()
	is := signintest.New(t, "factory", "client-secret", "factory-admins")
	ctx, cancel := context.WithCancel(context.Background())
	_, err := signin.DeviceLogin(ctx, cliClient(is), func(signin.DeviceCode) { cancel() })
	if !errors.Is(err, context.Canceled) || errors.Is(err, signin.ErrCodeExpired) {
		t.Errorf("DeviceLogin: %v, want context.Canceled", err)
	}
}

func TestDeviceLoginRefusals(t *testing.T) {
	t.Parallel()
	is := signintest.New(t, "factory", "client-secret", "factory-admins")
	if _, err := signin.DeviceLogin(context.Background(), signin.CLIClient{Issuer: is.URL, ClientID: "someone-else"}, func(signin.DeviceCode) {}); err == nil {
		t.Error("an unknown client signed in")
	}
	if _, err := signin.DeviceLogin(context.Background(), signin.CLIClient{Issuer: "http://127.0.0.1:1", ClientID: "x"}, func(signin.DeviceCode) {}); err == nil {
		t.Error("an unreachable issuer signed in")
	}
	// An ID token for another audience is refused before it is stored.
	is.SetClaims(func(c map[string]any) { c["aud"] = "factory" })
	is.DeviceAnswers("")
	if _, err := signin.DeviceLogin(context.Background(), cliClient(is), func(signin.DeviceCode) {}); err == nil {
		t.Error("an ID token for another client was accepted")
	}
}

func TestLoginFresh(t *testing.T) {
	t.Parallel()
	is := signintest.New(t, "factory", "client-secret", "factory-admins")
	is.DeviceAnswers("")
	l, err := signin.DeviceLogin(context.Background(), cliClient(is), func(signin.DeviceCode) {})
	if err != nil {
		t.Fatal(err)
	}
	same, err := l.Fresh(context.Background(), time.Now())
	if err != nil || same != l {
		t.Errorf("Fresh of a valid login: %v, changed %v", err, same != l)
	}
	later := l.Expiry.Add(time.Minute)
	refreshed, err := l.Fresh(context.Background(), later)
	if err != nil {
		t.Fatalf("Fresh after expiry: %v", err)
	}
	if refreshed.IDToken == l.IDToken || refreshed.RefreshToken == l.RefreshToken || refreshed.Name != l.Name {
		t.Errorf("refresh kept the old tokens or lost the name: %+v", redact(refreshed))
	}
	// The issuer took the old refresh token; using it again fails.
	if _, err := l.Fresh(context.Background(), later); !errors.Is(err, signin.ErrLoginExpired) {
		t.Errorf("a spent refresh token: %v, want ErrLoginExpired", err)
	}
	l.RefreshToken = ""
	if _, err := l.Fresh(context.Background(), later); !errors.Is(err, signin.ErrLoginExpired) {
		t.Errorf("no refresh token: %v, want ErrLoginExpired", err)
	}
}

func TestLoginFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "factory", "login.json")
	if _, err := signin.LoadLogin(path); !errors.Is(err, signin.ErrNoLogin) {
		t.Errorf("LoadLogin of no file: %v, want ErrNoLogin", err)
	}
	l := signin.Login{Server: "http://f", IDToken: "id", RefreshToken: "rt", Name: "alice", Expiry: time.Now().Truncate(time.Second).UTC()}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := signin.LoadLogin(path); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Errorf("LoadLogin of a file others can read: %v, want a refusal that says chmod 600", err)
	}
	if err := signin.SaveLogin(path, l); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want 0600", info.Mode().Perm())
	}
	got, err := signin.LoadLogin(path)
	if err != nil || !got.Expiry.Equal(l.Expiry) || got.IDToken != "id" || got.Server != "http://f" {
		t.Errorf("LoadLogin: %+v, %v", redact(got), err)
	}
}

// redact keeps the tokens out of test output.
func redact(l signin.Login) signin.Login {
	l.IDToken, l.RefreshToken = "<id>", "<refresh>"
	return l
}
