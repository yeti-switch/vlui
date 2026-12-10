// Package auth implements OIDC login (authorization code + PKCE) and a signed
// session cookie.
//
// Provider-agnostic by design: everything is learned from the issuer's discovery
// document, so Keycloak, Authentik, Okta, Google, Entra — anything conformant —
// works with only an issuer URL and a client id. Endpoints can be given by hand
// for a provider that publishes no discovery document.
//
// There is no session store. The cookie is signed and carries the user itself,
// which is what lets this application keep its promise of having no database.
package auth

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

type Config struct {
	// Enabled turns authentication on. Off means every request is anonymous —
	// acceptable only behind an IP allowlist or on a trusted network.
	Enabled bool `yaml:"enabled"`

	// Issuer is the OIDC issuer URL, e.g. https://keycloak.example/realms/yeti.
	// Its /.well-known/openid-configuration supplies everything else.
	Issuer string `yaml:"issuer"`

	ClientID     string `yaml:"client_id"`
	ClientSecret string `yaml:"client_secret"`

	// RedirectURL must be registered with the provider and must match exactly,
	// including the base path: https://logs.example.com/logs/api/auth/callback
	RedirectURL string `yaml:"redirect_url"`

	// Scopes defaults to openid, profile, email.
	Scopes []string `yaml:"scopes"`

	// Endpoints override discovery, for a provider that publishes no
	// /.well-known/openid-configuration. Leave empty to discover.
	AuthURL     string `yaml:"auth_url"`
	TokenURL    string `yaml:"token_url"`
	JWKSURL     string `yaml:"jwks_url"`
	UserInfoURL string `yaml:"userinfo_url"`

	// Timeout bounds every request this process makes to the IdP: the discovery
	// document, the JWKS fetch, the token exchange.
	//
	// It exists because the default is no timeout at all — an IdP that accepts
	// the connection and never answers, or an address that swallows the SYN,
	// leaves the call hanging on the kernel's own retry limit, which is over
	// two minutes. Ten seconds is generous for a document a provider serves
	// from memory, and short enough that a broken one is a log line rather than
	// a stall.
	Timeout time.Duration `yaml:"timeout"`

	// CookieSecret signs the session cookie. At least 32 bytes. Rotating it
	// logs everyone out, which is also how you revoke every session at once.
	//
	// Empty generates a random one at startup, which is convenient for a trial
	// and wrong for a deployment, in two ways worth spelling out:
	//
	//   - Every restart signs everyone out. A rolling update, a crash, a config
	//     reload: each one invalidates every session.
	//
	//   - More than one instance means more than one secret. A session created
	//     against one is refused by the others, so behind a load balancer
	//     people are signed out at random, on some requests and not others,
	//     which reads as a broken application rather than a missing setting.
	//
	// New logs a warning when it generates one.
	CookieSecret string `yaml:"cookie_secret"`
	CookieName   string `yaml:"cookie_name"`

	// SecureCookie marks the cookie Secure. Leave true; set false only to test
	// over plain HTTP on localhost.
	SecureCookie *bool `yaml:"secure_cookie"`

	// SessionTTL is how long a login lasts before the user is sent back to the
	// provider. There is no refresh-token flow: this is a log viewer, and a
	// silent re-auth against a live IdP session is cheap.
	SessionTTL time.Duration `yaml:"session_ttl"`

	// Logout decides what "Sign out" means:
	//
	//   local    (default) — drop our session only. The IdP session survives, so
	//                        signing in again is a click with no password
	//                        prompt. That is the SSO contract, and it is what
	//                        most apps do: it does not touch any other app
	//                        sharing the issuer.
	//
	//   provider           — RP-initiated logout: also end the IdP session, via
	//                        end_session_endpoint. This signs the user out of
	//                        EVERY app on that IdP. That is a large blast radius
	//                        for a button in a log viewer, so it is opt-in.
	Logout string `yaml:"logout"`

	// PostLogoutRedirectURL is where the provider returns the user after an
	// RP-initiated logout. It must be registered with the provider. Only used
	// when logout is "provider".
	PostLogoutRedirectURL string `yaml:"post_logout_redirect_url"`

	// AllowedGroups, when set, requires the ID token to carry one of these in
	// GroupsClaim. Authorisation, as opposed to authentication: without it,
	// anyone the IdP knows can read every log line this tenant holds.
	AllowedGroups []string `yaml:"allowed_groups"`

	// GroupsClaim names the claim the group or role names are read from. It
	// defaults to "groups", which is what most providers emit, and it takes a
	// dotted path for the ones that nest:
	//
	//   groups                              most providers
	//   urn:zitadel:iam:org:project:roles   Zitadel
	//   resource_access.vlui.roles          Keycloak client roles
	//   roles                               Auth0, Entra (with a mapper)
	//
	// The SHAPE is not configured, because it does not have to be: an array of
	// strings, an object whose keys are the names (Zitadel), or a lone string
	// are all read the same way. See claimValues.
	GroupsClaim string `yaml:"groups_claim"`

	// MCP turns on the /mcp endpoint for AI agents. See MCPConfig.
	MCP MCPConfig `yaml:"mcp"`
}

// MCPConfig makes vlui an OAuth resource server for the MCP endpoint: the
// agent signs in at the same issuer, with a client registered for it, and sends
// the access token it got as a Bearer header.
type MCPConfig struct {
	Enabled bool `yaml:"enabled"`

	// ResourceURL is the public URL of the endpoint, as the agent is given it,
	// base path included: https://logs.example.com/logs/mcp. Required.
	ResourceURL string `yaml:"resource_url"`

	// ClientIDs are the clients whose access tokens are accepted. Required:
	// some providers give every access token the issuer as its audience,
	// whichever application it was issued to, so without this a token handed to
	// some other application on the same issuer would open the logs too.
	ClientIDs []string `yaml:"client_ids"`

	// Audience, when set, must be one of the token's aud values — for a provider
	// that does scope access tokens by audience, such as Zitadel (the project id).
	Audience string `yaml:"audience"`

	// RequireATJWT refuses tokens whose JOSE typ is not at+jwt (RFC 9068). It is
	// what keeps an ID token, signed by the same keys, from being replayed as an
	// access token. Default true; turn it off only for a provider that issues
	// JWT access tokens without that header. Off, every token is also put to
	// the provider's userinfo endpoint, which accepts access tokens only — so
	// one is then required, and costs a call per token (cached).
	RequireATJWT *bool `yaml:"require_at_jwt"`

	// CallbackPort is the localhost port in the redirect URI registered for
	// the agent's client (http://localhost:<port>/callback). vlui never uses
	// it; the UI puts it in the connect command it shows, since the agent must
	// listen on exactly that port. 0 leaves it out.
	CallbackPort int `yaml:"callback_port"`

	// ServerName is the name the UI's connect instructions give the server in
	// the agent's config: `claude mcp add … <name> …` and the .mcp.json key.
	// Default "vlui"; set it per install, e.g. vlui-prod, so a user connected
	// to several keeps them apart. Letters, digits, "-" and "_", starting with
	// a letter or digit: what Claude Code accepts, safe to paste into a shell
	// unquoted, and never mistaken for an option.
	ServerName string `yaml:"server_name"`
}

// DefaultServerName is server_name when the config gives none.
const DefaultServerName = "vlui"

// serverNameRe starts with a letter or digit: a leading "-" would be read as an
// option by `claude mcp add`.
var serverNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// Validate reports whether this configuration could start, without contacting
// the provider. It is what `vlui -check-config` calls: the deeper checks live
// in New, which also performs OIDC discovery, and a config check that needed a
// reachable IdP would be useless in exactly the moment you want it — before a
// restart, or in CI.
//
// The receiver is a copy, so filling in defaults here cannot affect the caller.
func (c Config) Validate() error {
	c.applyDefaults()
	return c.validate()
}

func (c *Config) applyDefaults() {
	if len(c.Scopes) == 0 {
		c.Scopes = []string{"openid", "profile", "email"}
	}
	if c.CookieName == "" {
		c.CookieName = "vlui_session"
	}
	if c.SessionTTL == 0 {
		c.SessionTTL = 12 * time.Hour
	}
	if c.GroupsClaim == "" {
		c.GroupsClaim = "groups"
	}
	if c.Logout == "" {
		c.Logout = LogoutLocal
	}
	if c.SecureCookie == nil {
		t := true
		c.SecureCookie = &t
	}
	if c.Timeout <= 0 {
		c.Timeout = 10 * time.Second
	}
	if c.MCP.ServerName == "" {
		c.MCP.ServerName = DefaultServerName
	}
	if c.MCP.RequireATJWT == nil {
		t := true
		c.MCP.RequireATJWT = &t
	}
}

func (c *Config) validate() error {
	// Required with hand-given endpoints too: nothing is fetched from it then,
	// but every ID token's iss claim is checked against it, and without it no
	// login could ever succeed.
	if c.Issuer == "" {
		return fmt.Errorf("auth: issuer is required — with auth_url/token_url/jwks_url given by hand too, as it must equal the iss claim of the ID tokens")
	}
	if c.AuthURL != "" && (c.TokenURL == "" || c.JWKSURL == "") {
		return fmt.Errorf("auth: token_url and jwks_url are required when auth_url is given by hand")
	}
	// The other way round too: without auth_url the endpoints come from
	// discovery, so a token_url or jwks_url on its own would be ignored without
	// a word — against a provider with no discovery document, that is logins
	// that never work.
	if c.AuthURL == "" && (c.TokenURL != "" || c.JWKSURL != "") {
		return fmt.Errorf("auth: auth_url is required when token_url or jwks_url is given by hand — without it they are ignored and the endpoints are discovered")
	}
	if c.ClientID == "" {
		return fmt.Errorf("auth: client_id is required")
	}
	if c.RedirectURL == "" {
		return fmt.Errorf("auth: redirect_url is required and must match what the provider has registered")
	}
	// Empty is allowed: New generates one. A SHORT one is not — that is worse
	// than none, because it looks like security while being guessable, and
	// unlike an empty value it is clearly something somebody meant.
	if c.CookieSecret != "" && len(c.CookieSecret) < 32 {
		return fmt.Errorf("auth: cookie_secret must be at least 32 bytes (got %d); leave it empty to have one generated", len(c.CookieSecret))
	}
	if c.Logout != LogoutLocal && c.Logout != LogoutProvider {
		return fmt.Errorf("auth: logout must be %q or %q, got %q",
			LogoutLocal, LogoutProvider, c.Logout)
	}
	if c.MCP.Enabled {
		// The issuer is what the agent is sent to and what every token's iss
		// is checked against, so hand-given endpoints do not replace it here.
		if c.Issuer == "" {
			return fmt.Errorf("auth.mcp: auth.issuer is required — it is where the agent signs in, and must equal the iss claim of the access tokens")
		}
		if len(c.MCP.ClientIDs) == 0 {
			return fmt.Errorf("auth.mcp: client_ids is required — the access tokens of which clients may read logs")
		}
		for i, id := range c.MCP.ClientIDs {
			// An empty entry would match a token that names no client at all.
			if strings.TrimSpace(id) == "" {
				return fmt.Errorf("auth.mcp: client_ids[%d] is empty", i)
			}
		}
		u, err := url.Parse(c.MCP.ResourceURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("auth.mcp: resource_url %q must be an absolute http(s) URL, e.g. https://logs.example.com/mcp", c.MCP.ResourceURL)
		}
		if c.MCP.CallbackPort < 0 || c.MCP.CallbackPort > 65535 {
			return fmt.Errorf("auth.mcp: callback_port %d is not a port", c.MCP.CallbackPort)
		}
		if !serverNameRe.MatchString(c.MCP.ServerName) {
			return fmt.Errorf("auth.mcp: server_name %q must be 1-64 letters, digits, \"-\" or \"_\", starting with a letter or digit", c.MCP.ServerName)
		}
	}
	return nil
}

const (
	LogoutLocal    = "local"
	LogoutProvider = "provider"
)
