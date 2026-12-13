package main

import (
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/autobutler-org/factory/internal/signin"
)

// oidcSecretEnv holds the OIDC client secret. It has no flag, so the secret
// stays out of process listings.
const oidcSecretEnv = "FACTORY_OIDC_CLIENT_SECRET"

type signInFlags struct {
	issuer, clientID, roles, publicURL, cliClientID *string
}

func addSignInFlags(fs *flag.FlagSet) signInFlags {
	return signInFlags{
		issuer:      fs.String("oidc-issuer", "", "OIDC issuer `URL` people sign in with; sign-in is off when unset. Needs --oidc-client-id, --oidc-roles, --public-url and "+oidcSecretEnv),
		clientID:    fs.String("oidc-client-id", "", "the factory's OIDC client `ID` at the issuer"),
		roles:       fs.String("oidc-roles", "", "comma-separated `group=role` pairs mapping a group in the ID token's groups claim to viewer, operator or admin, such as factory-admins=admin"),
		cliClientID: fs.String("oidc-cli-client-id", "", "the public OIDC client `ID` 'factory login' signs in with by the device flow; CLI sign-in is off when unset"),
		publicURL:   fs.String("public-url", "", "the `URL` people reach the factory at, such as https://factory.example.com; the OIDC redirect URI is it plus /auth/callback"),
	}
}

// config checks the settings and returns the OIDC client's configuration and
// parsed --public-url (if set), with ok false when sign-in is off. Its errors
// are usage errors.
func (f signInFlags) config() (cfg signin.Config, publicURL *url.URL, ok bool, err error) {
	secret := os.Getenv(oidcSecretEnv)
	if *f.issuer == "" {
		if *f.clientID != "" || *f.roles != "" || *f.cliClientID != "" || secret != "" {
			return cfg, nil, false, errors.New("--oidc-client-id, --oidc-cli-client-id, --oidc-roles and " + oidcSecretEnv + " need --oidc-issuer; set it, or unset them to leave sign-in off")
		}
		if *f.publicURL != "" {
			publicURL, err = parsePublicURL(*f.publicURL)
			if err != nil {
				return cfg, nil, false, err
			}
		}
		return cfg, publicURL, false, nil
	}
	var missing []string
	for _, m := range []struct{ name, value string }{
		{"--oidc-client-id", *f.clientID}, {"--oidc-roles", *f.roles}, {"--public-url", *f.publicURL}, {oidcSecretEnv, secret},
	} {
		if m.value == "" {
			missing = append(missing, m.name)
		}
	}
	if len(missing) > 0 {
		return cfg, nil, false, fmt.Errorf("sign-in with --oidc-issuer also needs %s", strings.Join(missing, ", "))
	}
	roles, err := signin.ParseRoles(*f.roles)
	if err != nil {
		return cfg, nil, false, fmt.Errorf("--oidc-roles: %w", err)
	}
	publicURL, err = parsePublicURL(*f.publicURL)
	if err != nil {
		return cfg, nil, false, err
	}
	return signin.Config{
		Issuer: *f.issuer, ClientID: *f.clientID, ClientSecret: secret,
		RedirectURL: strings.TrimSuffix(*f.publicURL, "/") + "/auth/callback", Roles: roles, CLIClientID: *f.cliClientID,
	}, publicURL, true, nil
}

func parsePublicURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || (u.Path != "" && u.Path != "/") {
		return nil, fmt.Errorf("--public-url %q: use the scheme and host people reach the factory at, such as https://factory.example.com", raw)
	}
	return u, nil
}
