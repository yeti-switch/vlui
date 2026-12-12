package auth

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	jose "github.com/go-jose/go-jose/v4"
)

/* The MCP endpoint is an OAuth resource server, not a second login.
 *
 * An agent cannot carry a browser cookie, so it signs in at the issuer itself —
 * with a client registered for it there — and sends the access token it got as
 * a Bearer header on every call. This file checks that token and turns it into
 * the same User the cookie yields, so which tools a caller may use is decided by
 * exactly the code that decides it for the UI.
 *
 * Cookies are not accepted on /mcp. A bearer token is never sent by a browser on
 * its own, so the endpoint has no cross-site request surface to defend.
 */

// MetadataPath is where the protected resource metadata (RFC 9728) is served,
// relative to the mount point: the path-insertion form for a resource at /mcp.
const MetadataPath = "/.well-known/oauth-protected-resource/mcp"

// BearerMiddleware authenticates /mcp by access token.
func (a *Auth) BearerMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqID := middleware.GetReqID(r.Context())
		raw, ok := bearerToken(r)
		if !ok {
			a.countBearer(BearerNoToken)
			a.bearerChallenge(w, http.StatusUnauthorized, "", "")
			return
		}
		if !a.Ready() {
			a.countBearer(BearerIdPDown)
			a.notReady(w, r)
			return
		}

		u, err := a.verifyAccess(r.Context(), raw)
		if errors.Is(err, errUpstream) {
			// The token may well be fine. A 401 would have the client throw it
			// away and sign in again — every agent at once, for an IdP blip.
			if r.Context().Err() == nil { // not the client hanging up
				a.countBearer(BearerIdPDown)
			}
			a.log.Warn("mcp: cannot check the access token, the IdP did not answer", "err", err, "request_id", reqID)
			w.Header().Set("Retry-After", "5")
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error": "the identity provider is not reachable, so the access token cannot be checked; retry shortly",
			})
			return
		}
		if errors.Is(err, errMisconfigured) {
			// Neither the token's fault nor an outage: retrying will not help,
			// and the operator is who can fix it.
			a.countBearer(BearerIdPError)
			a.log.Error("mcp: cannot check the access token", "err", err, "request_id", reqID)
			writeJSON(w, http.StatusInternalServerError, map[string]string{
				"error": "vlui cannot read the identity provider's answer about this token; this is a configuration problem, and vlui's log says what",
			})
			return
		}
		if err != nil {
			a.countBearer(BearerInvalid)
			a.log.Info("mcp: access token refused", "err", err, "request_id", reqID)
			// The reason goes to the log, not to the caller: it is about a
			// credential, and "wrong client" tells a prober what to try next.
			a.bearerChallenge(w, http.StatusUnauthorized, "invalid_token",
				"the access token is invalid, expired, or not issued for this resource")
			return
		}
		if err := a.authorize(u); err != nil {
			a.countBearer(BearerScope)
			a.log.Info("mcp: refused", "err", err, "request_id", reqID)
			// A plain 403, with no challenge. insufficient_scope would have the
			// client sign in again for more scopes, and no scope makes a user a
			// member of a group. Nor are the groups named: the account's whole
			// list goes in the log, where it does not have to fit a header.
			writeJSON(w, http.StatusForbidden, map[string]string{
				"error": "this account is not in any of the groups allowed to use vlui (auth.allowed_groups)",
			})
			return
		}
		a.countBearer(BearerOK)
		next.ServeHTTP(w, r.WithContext(WithUser(r.Context(), u)))
	})
}

// bearerToken takes the token from the Authorization header. The scheme is
// case-insensitive (RFC 9110 §11.1): "bearer" and "BEARER" are the same thing.
func bearerToken(r *http.Request) (string, bool) {
	scheme, tok, ok := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	tok = strings.TrimSpace(tok)
	return tok, tok != ""
}

// bearerChallenge answers 401 or 403 the way an MCP client expects (RFC 6750
// §3): the resource_metadata parameter is how it finds the issuer to sign in
// at, and the error code is what it shows the user.
func (a *Auth) bearerChallenge(w http.ResponseWriter, status int, code, desc string) {
	v := fmt.Sprintf(`Bearer resource_metadata=%q`, a.metadataURL())
	if code != "" {
		v += fmt.Sprintf(`, error=%q, error_description=%q`, code, desc)
	}
	w.Header().Set("WWW-Authenticate", v)
	msg := "not authenticated: send an access token as Authorization: Bearer"
	if desc != "" {
		msg = desc
	}
	writeJSON(w, status, map[string]string{"error": msg})
}

// metadataURL is what the challenge points at: on the host of the resource
// URL, under base_path. That is always routed to vlui, which the RFC 9728
// location (MetadataRootPath) is not when a proxy forwards only base_path.
func (a *Auth) metadataURL() string {
	u, err := url.Parse(a.cfg.MCP.ResourceURL)
	if err != nil {
		return a.base + MetadataPath
	}
	return u.Scheme + "://" + u.Host + a.base + MetadataPath
}

// MetadataRootPath is where RFC 9728 puts the metadata for the resource: at
// the host root, with the resource's path appended — /logs/mcp with a
// base_path of /logs. A client that derives the URL instead of reading the
// challenge looks there; it reaches vlui if the proxy forwards it.
func (a *Auth) MetadataRootPath() string {
	return "/.well-known/oauth-protected-resource" + a.base + "/mcp"
}

// ProtectedResourceMetadata serves RFC 9728's document for the /mcp resource.
func (a *Auth) ProtectedResourceMetadata(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 a.cfg.MCP.ResourceURL,
		"authorization_servers":    []string{a.cfg.Issuer},
		"scopes_supported":         a.cfg.Scopes,
		"bearer_methods_supported": []string{"header"},
		"resource_name":            "vlui",
	})
}

// verifyAccess checks an access token and yields the user it speaks for.
func (a *Auth) verifyAccess(ctx context.Context, raw string) (User, error) {
	key := tokenKey(raw)
	if u, ok := a.tokens.get(key, time.Now()); ok {
		return u, nil
	}

	a.mu.RLock()
	verifier, userinfoURL := a.access, a.userinfoURL
	a.mu.RUnlock()
	if verifier == nil {
		return User{}, fmt.Errorf("%w: the issuer's discovery document names no jwks_uri", errMisconfigured)
	}

	// go-oidc ignores typ, and an ID token is signed by the same keys: without
	// this an ID token, which any client of the issuer receives, would pass.
	if *a.cfg.MCP.RequireATJWT {
		typ, err := jwtType(raw)
		if err != nil {
			return User{}, err
		}
		if typ != "at+jwt" && typ != "application/at+jwt" {
			return User{}, fmt.Errorf("token typ is %q, not at+jwt", typ)
		}
	}

	ctx = a.clientContext(ctx)
	tok, err := verifier.Verify(ctx, raw)
	if err != nil {
		// go-oidc formats the JWKS fetch failure with %v, so errors.Is cannot
		// see it; its message is the only mark. A test pins it, so an upgrade
		// that rewords it fails there rather than turning outages into 401s.
		if strings.Contains(err.Error(), "fetching keys") {
			return User{}, fmt.Errorf("%w: %v", errUpstream, err)
		}
		return User{}, err
	}
	var claims map[string]any
	if err := tok.Claims(&claims); err != nil {
		return User{}, fmt.Errorf("access token claims: %w", err)
	}

	client := str(claims["client_id"])
	if client == "" {
		client = str(claims["azp"])
	}
	if !slices.Contains(a.cfg.MCP.ClientIDs, client) {
		return User{}, fmt.Errorf("token was issued to client %q, which is not in auth.mcp.client_ids", client)
	}
	if aud := a.cfg.MCP.Audience; aud != "" && !slices.Contains(tok.Audience, aud) {
		return User{}, fmt.Errorf("token audience %v does not include %q", tok.Audience, aud)
	}

	u := User{Subject: tok.Subject}
	profile := []map[string]any{claims}

	/* Without the typ check, nothing above tells an ID token — which every
	 * client of the issuer receives, signed with the same keys — from an access
	 * token. Userinfo does: OIDC Core §5.3 has it accept access tokens only, so
	 * asking it about this one is the independent check. It is asked whether or
	 * not the groups are in the token, and its refusal refuses the token.
	 */
	_, groupsInToken := claimAt(claims, a.cfg.GroupsClaim)
	mustAsk := !*a.cfg.MCP.RequireATJWT
	if mustAsk && userinfoURL == "" {
		return User{}, fmt.Errorf("%w: require_at_jwt is off, and without a userinfo endpoint nothing tells an ID token from an access token", errMisconfigured)
	}

	// The groups claim may be in the token (Zitadel, with roles asserted) or
	// only at userinfo (uauth). Asking userinfo also has uauth refuse a user who
	// was disabled after the token was issued.
	if groupsInToken && !mustAsk {
		u.Groups = claimValues(claims, a.cfg.GroupsClaim)
	} else if userinfoURL != "" {
		info, err := a.userinfo(ctx, userinfoURL, raw)
		if err != nil {
			return User{}, err
		}
		// OIDC Core §5.3.2: a userinfo answer about anyone else is discarded.
		if sub := str(info["sub"]); sub != tok.Subject {
			return User{}, fmt.Errorf("userinfo is about subject %q, the token about %q", sub, tok.Subject)
		}
		// Read from the userinfo document as a whole, not merged into the
		// token's claims: a merge by top-level key would lose a nested path
		// whose parent the token has and whose leaf only userinfo has. Asked
		// only as the check above, the token's own groups still win.
		if groupsInToken {
			u.Groups = claimValues(claims, a.cfg.GroupsClaim)
		} else {
			u.Groups = claimValues(info, a.cfg.GroupsClaim)
		}
		profile = append(profile, info)
	} else {
		// Nowhere to learn groups from: the user is in none. That fails
		// closed — allowed_groups refuses, restricted tools stay hidden —
		// and costs nothing where groups are not used at all.
		a.log.Debug("mcp: access token carries no groups claim and there is no userinfo endpoint",
			"groups_claim", a.cfg.GroupsClaim, "sub", tok.Subject)
	}

	// A token with the groups in it may still not say who the user is:
	// Zitadel's carries the roles but no email or name, which would leave
	// log lines naming a bare subject id. Userinfo is then asked for the
	// name alone. The provider refusing the token still refuses it, as it
	// would where userinfo is asked for groups; the provider being down or
	// slow does not, since all that is missing is a display name. That user
	// is cached only briefly, so the name is fetched again soon.
	nameless := false
	if len(profile) == 1 && str(claims["email"]) == "" && str(claims["name"]) == "" && str(claims["preferred_username"]) == "" && userinfoURL != "" {
		pctx, cancel := context.WithTimeout(ctx, profileTimeout)
		info, err := a.userinfo(pctx, userinfoURL, raw)
		cancel()
		switch sub := str(info["sub"]); {
		case errors.Is(err, errUpstream) || errors.Is(err, errMisconfigured) || errors.Is(err, context.DeadlineExceeded):
			a.log.Warn("mcp: cannot read the user's name from userinfo", "err", err, "sub", tok.Subject)
			nameless = true
		case err != nil:
			return User{}, err
		case sub == "":
			// Not a conformant answer, but not about anyone else either:
			// nothing in it is trusted, and the token stands on its own.
			a.log.Warn("mcp: userinfo answer has no sub, its profile is ignored", "sub", tok.Subject)
			nameless = true
		case sub != tok.Subject:
			return User{}, fmt.Errorf("userinfo is about subject %q, the token about %q", sub, tok.Subject)
		default:
			profile = append(profile, info)
		}
	}

	first := func(names ...string) string {
		for _, c := range profile {
			for _, n := range names {
				if v := str(c[n]); v != "" {
					return v
				}
			}
		}
		return ""
	}
	u.Email = first("email")
	u.Name = first("name", "preferred_username")
	if u.Name == "" {
		u.Name = u.Email
	}

	// Until the token expires, but no longer than tokenCacheMax: a role taken
	// away at the provider should not outlive it here by a token's lifetime.
	until := time.Now().Add(tokenCacheMax)
	if nameless {
		until = time.Now().Add(profileRetry)
	}
	if tok.Expiry.Before(until) {
		until = tok.Expiry
	}
	a.tokens.put(key, u, until)
	return u, nil
}

func (a *Auth) userinfo(ctx context.Context, endpoint, raw string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+raw)
	req.Header.Set("Accept", "application/json")
	res, err := a.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: userinfo: %v", errUpstream, err)
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests:
		return nil, fmt.Errorf("%w: userinfo: %s", errUpstream, res.Status)
	case res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden:
		// The provider no longer stands behind this token.
		return nil, fmt.Errorf("userinfo: %s", res.Status)
	case res.StatusCode != http.StatusOK:
		// A 404 or a 405 is a userinfo_url that is wrong, not a token that
		// is: telling every agent its token is invalid would only have them
		// all sign in again, to the same answer.
		return nil, fmt.Errorf("%w: userinfo %s answered %s", errMisconfigured, endpoint, res.Status)
	}
	if ct := res.Header.Get("Content-Type"); strings.HasPrefix(ct, "application/jwt") {
		return nil, fmt.Errorf("%w: userinfo answers signed (%s), which vlui does not read; have the provider answer userinfo as JSON", errMisconfigured, ct)
	}
	var out map[string]any
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("%w: userinfo %s did not answer JSON: %v", errMisconfigured, endpoint, err)
	}
	return out, nil
}

// errUpstream marks a failure to ask the IdP, as opposed to an answer that
// refuses the token: the first is 503, the second 401.
var errUpstream = errors.New("identity provider unavailable")

// errMisconfigured marks an answer from the IdP that vlui cannot use whatever
// the token: a wrong userinfo_url, a userinfo answer that is not JSON. 500, and
// an error in the log, since neither the agent nor a retry can fix it.
var errMisconfigured = errors.New("identity provider misconfigured")

// jwtType reads the typ of a compact JWS with go-jose, the parser go-oidc
// itself uses, so both agree on what the token is. The signature is checked
// afterwards by the verifier; nothing else here is trusted.
func jwtType(raw string) (string, error) {
	jws, err := jose.ParseSigned(raw, signingAlgs)
	if err != nil {
		return "", fmt.Errorf("not a JWT: %w", err)
	}
	if len(jws.Signatures) != 1 {
		return "", errors.New("not a JWT: expected exactly one signature")
	}
	typ, _ := jws.Signatures[0].Protected.ExtraHeaders[jose.HeaderType].(string)
	return strings.ToLower(typ), nil
}

// signingAlgs are the asymmetric algorithms a provider may sign with; the
// verifier narrows them further to what the provider advertises.
var signingAlgs = []jose.SignatureAlgorithm{
	jose.RS256, jose.RS384, jose.RS512,
	jose.PS256, jose.PS384, jose.PS512,
	jose.ES256, jose.ES384, jose.ES512,
	jose.EdDSA,
}

// claimAt reports whether the claim claimValues would read is present at all —
// an empty list in the token is an answer; a missing claim is not.
func claimAt(claims map[string]any, path string) (any, bool) {
	if v, ok := claims[path]; ok {
		return v, true
	}
	var cur any = claims
	for _, part := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[part]; !ok {
			return nil, false
		}
	}
	return cur, true
}

func tokenKey(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return string(sum[:])
}

/* tokenCache spares the userinfo round trip on every MCP call: an agent makes
 * several per question, each with the same token.
 *
 * Keyed by the token's hash, so the map holds nothing that could be replayed.
 * No background sweeper — expired entries go when the map is full — so there is
 * no goroutine to stop.
 */
type tokenCache struct {
	mu sync.Mutex
	m  map[string]cachedUser
}

type cachedUser struct {
	user  User
	until time.Time
}

const (
	tokenCacheMax  = 5 * time.Minute
	tokenCacheSize = 1024

	// profileTimeout bounds the userinfo call made only for a display name;
	// profileRetry is how long a user cached without one is kept before it
	// is asked again.
	profileTimeout = 2 * time.Second
	profileRetry   = 30 * time.Second
)

func (c *tokenCache) get(key string, now time.Time) (User, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[key]
	if !ok || !now.Before(e.until) {
		return User{}, false
	}
	return e.user, true
}

func (c *tokenCache) put(key string, u User, until time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]cachedUser{}
	}
	if len(c.m) >= tokenCacheSize {
		now := time.Now()
		for k, e := range c.m {
			if !now.Before(e.until) {
				delete(c.m, k)
			}
		}
		// Still full of live tokens: start over rather than grow without bound.
		// The cost is one userinfo call per token, once.
		if len(c.m) >= tokenCacheSize {
			clear(c.m)
		}
	}
	c.m[key] = cachedUser{user: u, until: until}
}

// Results of a bearer check, as OnBearer is told them.
const (
	BearerOK       = "ok"
	BearerNoToken  = "no_token"
	BearerInvalid  = "invalid_token"
	BearerScope    = "insufficient_scope"
	BearerIdPDown  = "idp_unavailable"
	BearerIdPError = "idp_error"
)

func (a *Auth) countBearer(result string) {
	if a.OnBearer != nil {
		a.OnBearer(result)
	}
}
