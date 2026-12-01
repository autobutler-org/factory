package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/autobutler-org/factory/internal/apiclient"
	"github.com/autobutler-org/factory/internal/signin"
)

// serverEnv names the server when --server is not given.
const serverEnv = "FACTORY_SERVER"

// clientEnv is the Environment section of every command that calls the API.
// The token comes from the environment only, so it stays out of process
// listings; without it, the sign-in 'factory login' stored for the server.
const clientEnv = `  FACTORY_SERVER       the server's URL when --server is not given
  FACTORY_API_TOKEN    an API token from 'factory tokens create', or the
                       token the server was started with. When unset, the
                       sign-in 'factory login' stored for the server is used`

// clientFlags are the flags of every command that calls the API.
type clientFlags struct {
	server, output *string
}

func addClientFlags(fs *flag.FlagSet) clientFlags {
	return clientFlags{
		server: fs.String("server", "", "the factory server's `URL`, such as http://127.0.0.1:8080 (default $FACTORY_SERVER)"),
		output: fs.String("output", "table", "output `format`: table or json"),
	}
}

// client is a command's connection to the server.
type client struct {
	*apiclient.Client
	ctx  context.Context // the command's, for the sign-in fail may offer
	name string          // the command, for error messages
	json bool            // --output json
	// envToken is FACTORY_API_TOKEN; signedIn is true when it is unset and
	// a sign-in is stored for this server, which the client then sends.
	envToken string
	signedIn bool
}

// connect checks the flags and returns the client. On a usage error it
// prints why and returns nil and the exit code.
func (f clientFlags) connect(ctx context.Context, s streams, name string) (*client, int) {
	if *f.output != "table" && *f.output != "json" {
		return nil, usageError(s, name, fmt.Sprintf("--output %q: use table or json", *f.output))
	}
	server, err := resolveServer(*f.server)
	if err != nil {
		return nil, usageError(s, name, err.Error())
	}
	envToken := os.Getenv(apiTokenEnv)
	_, stored, _ := loadLogin(server)
	return &client{
		Client: &apiclient.Client{URL: server, Token: func() (string, error) {
			if envToken != "" {
				return envToken, nil
			}
			l, _, err := storedLogin(ctx, server)
			return l.IDToken, err
		}},
		ctx:      ctx,
		name:     name,
		json:     *f.output == "json",
		envToken: envToken,
		signedIn: envToken == "" && stored,
	}, 0
}

// resolveServer is --server, else FACTORY_SERVER, checked to be an http or
// https URL. Its errors are usage errors.
func resolveServer(flagValue string) (string, error) {
	server := firstSet(flagValue, os.Getenv(serverEnv))
	if server == "" {
		return "", errors.New("no server: pass --server or set FACTORY_SERVER to its URL, such as http://127.0.0.1:8080")
	}
	u, err := url.Parse(server)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("server %q is not an http or https URL; use one such as http://127.0.0.1:8080", server)
	}
	return server, nil
}

// fail prints err with what to do about it and returns 1. notFound is the
// next step for a 404. When the server wants a sign-in, a terminal is
// offered 'factory login'.
func (c *client) fail(s streams, err error, notFound string) int {
	fmt.Fprintf(s.err, "factory %s: %s\n", c.name, c.explain(err, notFound))
	var apiErr *apiclient.Error
	wantsSignIn := errors.Is(err, signin.ErrLoginExpired) ||
		(errors.As(err, &apiErr) && apiErr.Status == http.StatusUnauthorized && apiErr.SignInURL != "" && c.envToken == "")
	if s.interactive && wantsSignIn && confirm(s, "Sign in now with 'factory login'?") &&
		dispatch(c.ctx, []string{"login", "--server", c.URL}, s) == 0 {
		fmt.Fprintf(s.err, "Run 'factory %s' again.\n", c.name)
	}
	return 1
}

// confirm asks question on a terminal and reports a yes; Enter is yes.
func confirm(s streams, question string) bool {
	fmt.Fprintf(s.out, "%s [Y/n] ", question)
	answer, _ := bufio.NewReader(s.in).ReadString('\n')
	a := strings.ToLower(strings.TrimSpace(answer))
	return a == "" || a == "y" || a == "yes"
}

func (c *client) explain(err error, notFound string) string {
	var apiErr *apiclient.Error
	switch {
	case errors.Is(err, apiclient.ErrUnreachable):
		return fmt.Sprintf("cannot reach the factory server at %s. Check --server or FACTORY_SERVER, and that the server is running.", c.URL)
	case !errors.As(err, &apiErr):
		return err.Error()
	case apiErr.Code == "":
		return fmt.Sprintf("the server answered %d with no factory error. Check that --server or FACTORY_SERVER points at a factory server; run 'factory doctor'.", apiErr.Status)
	case apiErr.Status == http.StatusUnauthorized && c.envToken != "":
		return "the server refused FACTORY_API_TOKEN: " + apiErr.Message + ". Set it to a current API token."
	case apiErr.Status == http.StatusUnauthorized && c.signedIn:
		return "the server refused your sign-in: " + apiErr.Message + "."
	case apiErr.Status == http.StatusUnauthorized && apiErr.SignInURL != "":
		return "the server needs you to sign in: run 'factory login', or set FACTORY_API_TOKEN to an API token an admin created with 'factory tokens create'."
	case apiErr.Status == http.StatusUnauthorized:
		return "the server needs an API token: set FACTORY_API_TOKEN to one an admin created with 'factory tokens create', " +
			"or to the token the server was started with."
	case apiErr.Code == "insufficient_scope", apiErr.Code == "no_role":
		return apiErr.Message + "."
	case apiErr.Status == http.StatusNotFound:
		return apiErr.Message + ". " + notFound
	case apiErr.Code == "internal":
		return fmt.Sprintf("the server failed: check its log for request ID %s, then retry.", apiErr.RequestID)
	}
	return fmt.Sprintf("the server refused: %s (%s). Run 'factory doctor' if the cause is not clear.", apiErr.Message, apiErr.Code)
}

// olderServer is the next step for a 404 from a route this binary expects.
const olderServer = "The server may be older than this factory; run 'factory doctor' to compare versions."

// printJSON writes v as indented JSON to stdout and returns the exit code.
func printJSON(s streams, v any) int {
	enc := json.NewEncoder(s.out)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		fmt.Fprintf(s.err, "factory: write the output: %v\n", err)
		return 1
	}
	return 0
}

func newTable(w io.Writer) *tabwriter.Writer { return tabwriter.NewWriter(w, 0, 0, 2, ' ', 0) }

// when formats a time for a table, in UTC.
func when(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05") }

// deref returns *p, or "" for nil.
func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
