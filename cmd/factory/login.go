package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/autobutler-org/factory/internal/apiclient"
	"github.com/autobutler-org/factory/internal/signin"
)

func loginCommand() command {
	return command{
		name:    "login",
		summary: "Sign in to a server from this terminal.",
		about: `Sign in to the server with its identity provider, by the OAuth device flow:
factory asks the server which issuer and client to use (GET /auth/cli), prints
a URL and a code, and waits while you approve the sign-in in a browser on any
device. The sign-in is stored, readable by you only, in factory/login.json
under your user config directory, and every other command sends it to this
server when FACTORY_API_TOKEN is not set. It refreshes on its own while the
identity provider allows; when it no longer can, run factory login again.
The sign-in is never printed. Signing in to another server replaces it.`,
		env: `  FACTORY_SERVER       the server's URL when --server is not given`,
		setup: func(fs *flag.FlagSet) runner {
			serverFlag := fs.String("server", "", "the factory server's `URL`, such as https://factory.example.com (default $FACTORY_SERVER)")
			return func(ctx context.Context, _ []string, s streams) int {
				server, err := resolveServer(*serverFlag)
				if err != nil {
					return usageError(s, "login", err.Error())
				}
				return login(ctx, s, server)
			}
		},
	}
}

// loginFail prints a login failure, which says what to do next, and
// returns 1.
func loginFail(s streams, format string, args ...any) int {
	fmt.Fprintf(s.err, "factory login: "+format+"\n", args...)
	return 1
}

func login(ctx context.Context, s streams, server string) int {
	anonymous := &client{Client: &apiclient.Client{URL: server}, name: "login"}
	var cli signin.CLIClient
	_, err := anonymous.Call(ctx, http.MethodGet, "/auth/cli", nil, nil, &cli)
	var apiErr *apiclient.Error
	switch {
	case errors.As(err, &apiErr) && (apiErr.Code == "sign_in_off" || apiErr.Code == "cli_sign_in_off"):
		return loginFail(s, "%s.", apiErr.Message)
	case errors.Is(err, apiclient.ErrUnreachable), errors.As(err, &apiErr):
		return loginFail(s, "%s", anonymous.explain(err, olderServer))
	case err != nil || cli.Issuer == "" || cli.ClientID == "":
		return loginFail(s, "the server at %s did not say which identity provider to sign in with. %s", server, olderServer)
	}

	l, err := signin.DeviceLogin(ctx, cli, func(d signin.DeviceCode) {
		fmt.Fprintf(s.err, "To sign in, open %s in a browser and enter the code %s.\n", d.VerificationURI, d.UserCode)
		if d.VerificationURIComplete != "" {
			fmt.Fprintf(s.err, "Or open %s, which carries the code.\n", d.VerificationURIComplete)
		}
		fmt.Fprintf(s.err, "Waiting for you to approve it (the code expires at %s UTC)...\n", when(d.Expiry))
	})
	switch {
	case errors.Is(err, context.Canceled):
		return loginFail(s, "canceled before the sign-in was approved. Run 'factory login' to start again.")
	case errors.Is(err, signin.ErrDenied):
		return loginFail(s, "%v. Run 'factory login' again, and approve the sign-in this time.", err)
	case errors.Is(err, signin.ErrCodeExpired):
		return loginFail(s, "%v. Run 'factory login' again, and approve it before the code expires.", err)
	case errors.Is(err, signin.ErrNoDeviceFlow):
		return loginFail(s, "%v, so the CLI cannot sign in. Ask the server's operator to use a client that allows the device flow "+
			"(--oidc-cli-client-id), or set FACTORY_API_TOKEN to an API token ('factory tokens create').", err)
	case err != nil:
		return loginFail(s, "%v. Check that this machine can reach the identity provider, then run 'factory login' again.", err)
	}
	l.Server = server

	// Ask the server before storing, so a sign-in it refuses is not kept.
	signedIn := &client{Client: &apiclient.Client{URL: server, Token: func() (string, error) { return l.IDToken, nil }}, name: "login", signedIn: true}
	var me struct {
		Name   string   `json:"name"`
		Scopes []string `json:"scopes"`
	}
	if _, err := signedIn.Call(ctx, http.MethodGet, "/api/v1/me", nil, nil, &me); err != nil {
		return loginFail(s, "the identity provider signed you in, but the factory server did not accept it: %s Nothing was stored.", signedIn.explain(err, olderServer))
	}
	path, err := signin.LoginPath()
	if err == nil {
		err = signin.SaveLogin(path, l)
	}
	if err != nil {
		return loginFail(s, "%v. Check that your user config directory is writable, then run 'factory login' again.", err)
	}
	fmt.Fprintf(s.out, "Signed in to %s as %s (%s).\n", server, me.Name, strings.Join(me.Scopes, ", "))
	if l.RefreshToken != "" {
		fmt.Fprintf(s.out, "The sign-in refreshes on its own; when the identity provider stops allowing that, run 'factory login' again.\n")
	} else {
		fmt.Fprintf(s.out, "The sign-in lasts until %s UTC; then run 'factory login' again.\n", when(l.Expiry))
	}
	if os.Getenv(apiTokenEnv) != "" {
		fmt.Fprintf(s.out, "FACTORY_API_TOKEN is set, and commands send it instead; unset it to use this sign-in.\n")
	}
	return 0
}

// loadLogin returns the stored sign-in when it is for server.
func loadLogin(server string) (signin.Login, bool, error) {
	path, err := signin.LoginPath()
	if err != nil {
		return signin.Login{}, false, err
	}
	l, err := signin.LoadLogin(path)
	switch {
	case errors.Is(err, signin.ErrNoLogin):
		return signin.Login{}, false, nil
	case err != nil:
		return signin.Login{}, false, err
	}
	return l, strings.TrimSuffix(l.Server, "/") == strings.TrimSuffix(server, "/"), nil
}

// storedLogin returns the stored sign-in for server, refreshed and stored
// again when its ID token is about to expire. ok is false when none is
// stored for server; an expired one is an error that says to sign in again.
func storedLogin(ctx context.Context, server string) (l signin.Login, ok bool, err error) {
	l, ok, err = loadLogin(server)
	if err != nil || !ok {
		return signin.Login{}, false, err
	}
	fresh, err := l.Fresh(ctx, time.Now())
	if err != nil {
		return l, true, fmt.Errorf("%w. Run 'factory login --server %s' to sign in again", err, server)
	}
	if fresh != l {
		path, err := signin.LoginPath()
		if err == nil {
			err = signin.SaveLogin(path, fresh)
		}
		if err != nil {
			return fresh, true, fmt.Errorf("store the refreshed sign-in: %w. Check that your user config directory is writable", err)
		}
	}
	return fresh, true, nil
}
