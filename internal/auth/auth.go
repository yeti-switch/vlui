package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"golang.org/x/oauth2"
)

type Auth struct {
	cfg  Config
	base string
	log  *slog.Logger

	// Every call to the IdP goes through this one, so cfg.Timeout bounds all of
	// them rather than each caller remembering to.
	http *http.Client

	/* What discovery produces, and what therefore may not be there yet.
	 *
	 * Guarded because it is written by the background discovery goroutine and
	 * read by request handlers. An RWMutex rather than an atomic: three fields
	 * become valid together, and a login that read a new endpoint with an old
	 * verifier would be a bug nobody could reproduce.
	 */
	mu       sync.RWMutex
	oauth    *oauth2.Config
	verifier *oidc.IDTokenVerifier
	// access verifies access tokens for /mcp: the same keys and issuer, with no
	// client id check — the audience of an access token is not our client id,
	// and which clients are accepted is decided in verifyAccess instead.
	access *oidc.IDTokenVerifier
	// userinfoURL is where groups are read from when an access token carries
	// none.
	userinfoURL string
	// logoutURL is the provider's RP-initiated logout endpoint, when it has one.
	logoutURL string

	// tokens caches verified MCP access tokens. See bearer.go.
	tokens tokenCache

	// accessKeys is the key set behind access; under mu. Kept for tests,
	// which age it to see a rotation picked up.
	accessKeys *accessKeys

	// OnBearer, when set, is told the result of every bearer check on /mcp
	// (the Bearer* constants). Set it before serving.
	OnBearer func(result string)
}

type ctxKey struct{}

/* New sets up OIDC without talking to the issuer.
 *
 * Discovery runs in the background and retries until it succeeds. It used to
 * run here, and a failure stopped the process: the reasoning was that starting
 * with authentication silently broken would serve every log line to anyone.
 * That reasoning was wrong in one direction and right in the other.
 *
 * It is right that nothing may be served unauthenticated. That is not what
 * discovery decides: sessions are verified against the cookie signature on
 * every request, so an app that has never reached its IdP still refuses
 * everyone who has no valid session. What discovery gates is signing IN.
 *
 * It is wrong that the process should die for it. An IdP that is unreachable
 * for a minute took the whole deployment down with it — the pod never bound its
 * port, the startup probe found nothing, and every reader with a valid session
 * lost the logs they were reading over somebody else's outage. Now the app
 * starts, existing sessions carry on, new logins answer 503 with the reason,
 * and the moment the IdP answers, logins work again with no restart.
 */
func New(ctx context.Context, cfg Config, base string, log *slog.Logger) (*Auth, error) {
	cfg.applyDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}

	// A generated secret is a working session cookie and a broken deployment,
	// so it says so once, loudly, rather than being discovered when people
	// start reporting random logouts.
	if cfg.CookieSecret == "" {
		cfg.CookieSecret = randString()
		log.Warn("auth: cookie_secret is not set, so a random one was generated for this process",
			"consequence", "every restart signs everyone out, and a second instance will reject this one's sessions",
			"fix", "set auth.cookie_secret to a value of at least 32 bytes: openssl rand -hex 32")
	}

	a := &Auth{cfg: cfg, base: base, log: log, http: &http.Client{Timeout: cfg.Timeout}}

	if cfg.AuthURL != "" {
		// Endpoints given by hand: for a provider with no discovery document.
		// Nothing to discover, so this path is ready before it returns —
		// NewRemoteKeySet fetches the keys lazily, on the first verification.
		ks := oidc.NewRemoteKeySet(a.clientContext(ctx), cfg.JWKSURL)
		a.setProvider(
			oauth2.Endpoint{AuthURL: cfg.AuthURL, TokenURL: cfg.TokenURL},
			oidc.NewVerifier(cfg.Issuer, ks, &oidc.Config{ClientID: cfg.ClientID}),
			a.accessVerifier(cfg.JWKSURL),
			cfg.UserInfoURL,
			"",
		)
		log.Info("OIDC configured from the endpoints in the config", "issuer", cfg.Issuer, "client_id", cfg.ClientID)
		if cfg.MCP.Enabled {
			// An agent finds where to sign in from the issuer's own discovery
			// document; vlui cannot hand it endpoints it was given by hand.
			log.Warn("auth.mcp is enabled with OIDC endpoints given by hand: AI agents can sign in only if the issuer also publishes /.well-known/openid-configuration or /.well-known/oauth-authorization-server",
				"issuer", cfg.Issuer)
		}
		return a, nil
	}

	go a.discover(ctx)
	return a, nil
}

// The interval between discovery attempts, doubling from the first to the
// second: often enough that an IdP coming up is picked up promptly, rare enough
// that an IdP that is gone for the weekend does not fill the log.
const (
	discoveryRetryMin = 2 * time.Second
	discoveryRetryMax = 30 * time.Second
)

// discover fetches the discovery document until it gets one, and then stops.
// Until it does, signing in answers 503; everything else is unaffected.
func (a *Auth) discover(ctx context.Context) {
	wait := discoveryRetryMin

	for {
		err := a.tryDiscover(ctx)
		if err == nil {
			a.log.Info("OIDC configured", "issuer", a.cfg.Issuer, "client_id", a.cfg.ClientID)
			return
		}
		if ctx.Err() != nil {
			return
		}

		a.log.Warn("OIDC discovery failed; signing in is unavailable until it succeeds",
			"issuer", a.cfg.Issuer, "retry_in", wait, "err", err)

		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if wait *= 2; wait > discoveryRetryMax {
			wait = discoveryRetryMax
		}
	}
}

func (a *Auth) tryDiscover(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(a.clientContext(ctx), a.cfg.Timeout)
	defer cancel()

	provider, err := oidc.NewProvider(ctx, a.cfg.Issuer)
	if err != nil {
		return fmt.Errorf("OIDC discovery on %s: %w", a.cfg.Issuer, err)
	}

	// end_session_endpoint is optional, and not part of the core struct.
	var extra struct {
		EndSession string `json:"end_session_endpoint"`
		JWKS       string `json:"jwks_uri"`
	}
	logout, jwks := "", ""
	if err := provider.Claims(&extra); err == nil {
		logout, jwks = extra.EndSession, extra.JWKS
	}

	userinfo := provider.UserInfoEndpoint()
	if userinfo == "" {
		userinfo = a.cfg.UserInfoURL
	}

	a.setProvider(provider.Endpoint(),
		provider.Verifier(&oidc.Config{ClientID: a.cfg.ClientID}),
		a.accessVerifier(jwks),
		userinfo, logout)
	return nil
}

// accessVerifier checks the MCP endpoint's access tokens: the issuer's keys,
// through accessKeys (see keys.go), and no client id check — the audience of an
// access token is not our client id; which clients are accepted is decided in
// verifyAccess. Nil when there is no JWKS to check against, which verifyAccess
// answers as an IdP that is not ready.
func (a *Auth) accessVerifier(jwksURL string) *oidc.IDTokenVerifier {
	if jwksURL == "" {
		return nil
	}
	algs := make([]string, len(signingAlgs))
	for i, alg := range signingAlgs {
		algs[i] = string(alg)
	}
	ks := newAccessKeys(jwksURL, a.http, a.log)
	a.mu.Lock()
	a.accessKeys = ks
	a.mu.Unlock()
	return oidc.NewVerifier(a.cfg.Issuer, ks,
		&oidc.Config{SkipClientIDCheck: true, SupportedSigningAlgs: algs})
}

func (a *Auth) setProvider(endpoint oauth2.Endpoint, verifier, access *oidc.IDTokenVerifier, userinfoURL, logoutURL string) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.oauth = &oauth2.Config{
		ClientID:     a.cfg.ClientID,
		ClientSecret: a.cfg.ClientSecret,
		RedirectURL:  a.cfg.RedirectURL,
		Endpoint:     endpoint,
		Scopes:       a.cfg.Scopes,
	}
	a.verifier = verifier
	a.access = access
	a.userinfoURL = userinfoURL
	a.logoutURL = logoutURL
}

// provider returns what discovery produced, and whether it has happened yet.
func (a *Auth) provider() (*oauth2.Config, *oidc.IDTokenVerifier, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.oauth, a.verifier, a.oauth != nil
}

// Ready reports whether signing in is possible — that is, whether the IdP has
// answered at least once.
func (a *Auth) Ready() bool {
	_, _, ok := a.provider()
	return ok
}

// clientContext puts this app's bounded HTTP client where go-oidc and oauth2
// both look for one, so cfg.Timeout applies to discovery, to the JWKS fetch and
// to the token exchange alike.
func (a *Auth) clientContext(ctx context.Context) context.Context {
	return oidc.ClientContext(ctx, a.http)
}

// notReady answers a request that needs an IdP this process has not reached.
//
// 503 rather than 500: it is the state of something else, it is temporary, and
// it says so — including to a browser that lands here from the login gate.
func (a *Auth) notReady(w http.ResponseWriter, r *http.Request) {
	a.log.Warn("refused: the IdP has not answered discovery yet",
		"path", r.URL.Path, "issuer", a.cfg.Issuer, "request_id", middleware.GetReqID(r.Context()))

	writeJSON(w, http.StatusServiceUnavailable, map[string]string{
		"error": "the identity provider is not reachable, so signing in is not possible yet — " +
			"this will clear by itself when it answers; sessions already signed in are unaffected",
	})
}

// Routes are the auth endpoints. They are mounted inside /api but must stay
// outside the middleware, or logging in would require being logged in.
func (a *Auth) Routes() http.Handler {
	r := chi.NewRouter()
	r.Get("/login", a.login)
	r.Get("/callback", a.callback)
	r.Post("/logout", a.logout)
	r.Get("/me", a.me)
	return r
}

const stateCookie = "vlui_oidc"

// flow is the short-lived state carried across the redirect to the IdP.
type flow struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`  // PKCE
	Return   string `json:"rt"` // where the user was going
}

func (a *Auth) login(w http.ResponseWriter, r *http.Request) {
	oauth, _, ok := a.provider()
	if !ok {
		a.notReady(w, r)
		return
	}

	f := flow{
		State:    randString(),
		Nonce:    randString(),
		Verifier: oauth2.GenerateVerifier(),
		Return:   a.safeReturn(r.URL.Query().Get("return_to")),
	}

	// The flow lives in a signed cookie rather than in server memory, so the
	// login survives a restart and works across replicas with no shared store.
	payload, err := json.Marshal(f)
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, err)
		return
	}
	body := base64.RawURLEncoding.EncodeToString(payload)
	a.setCookie(w, stateCookie, body+"."+a.sign(body), 10*time.Minute)

	// PKCE even though this is a confidential client: it costs nothing and it
	// closes code interception if the redirect ever leaks.
	url := oauth.AuthCodeURL(f.State,
		oidc.Nonce(f.Nonce),
		oauth2.S256ChallengeOption(f.Verifier),
	)
	http.Redirect(w, r, url, http.StatusFound)
}

func (a *Auth) callback(w http.ResponseWriter, r *http.Request) {
	oauth, verifier, ok := a.provider()
	if !ok {
		// Reachable in one narrow case: discovery worked, the reader was sent
		// to the IdP, and this process was restarted before they came back.
		a.notReady(w, r)
		return
	}

	if e := r.URL.Query().Get("error"); e != "" {
		a.fail(w, r, http.StatusForbidden,
			fmt.Errorf("provider refused: %s: %s", e, r.URL.Query().Get("error_description")))
		return
	}

	c, err := r.Cookie(stateCookie)
	if err != nil {
		a.fail(w, r, http.StatusBadRequest, errors.New("no login in progress (cookie missing or expired)"))
		return
	}
	a.clearCookie(w, stateCookie)

	f, err := a.decodeFlow(c.Value)
	if err != nil {
		a.fail(w, r, http.StatusBadRequest, err)
		return
	}
	// CSRF: the state we get back must be the state we sent.
	if r.URL.Query().Get("state") != f.State {
		a.fail(w, r, http.StatusBadRequest, errors.New("state mismatch"))
		return
	}

	// The bounded client, so a provider that accepts the connection and then
	// says nothing costs cfg.Timeout rather than the reader's afternoon.
	ctx := a.clientContext(r.Context())

	token, err := oauth.Exchange(ctx, r.URL.Query().Get("code"),
		oauth2.VerifierOption(f.Verifier))
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, fmt.Errorf("token exchange: %w", err))
		return
	}

	raw, ok := token.Extra("id_token").(string)
	if !ok {
		// An OAuth2-only provider lands here, as does a conformant one whose
		// registered client is missing the `openid` scope. Say so plainly
		// rather than failing as a generic auth error.
		a.fail(w, r, http.StatusInternalServerError,
			errors.New("provider returned no id_token: it is OAuth2, not OIDC"))
		return
	}

	idToken, err := verifier.Verify(ctx, raw)
	if err != nil {
		a.fail(w, r, http.StatusForbidden, fmt.Errorf("id_token: %w", err))
		return
	}
	// Replay: the nonce binds this token to the login we started.
	if idToken.Nonce != f.Nonce {
		a.fail(w, r, http.StatusForbidden, errors.New("nonce mismatch"))
		return
	}

	user, err := a.userFrom(idToken)
	if err != nil {
		a.fail(w, r, http.StatusForbidden, err)
		return
	}
	if err := a.authorize(user); err != nil {
		a.fail(w, r, http.StatusForbidden, err)
		return
	}

	s := session{
		User:    user,
		Expires: time.Now().Add(a.cfg.SessionTTL).Unix(),
	}
	// Only carried when logout actually needs it as id_token_hint — see session.
	if a.cfg.Logout == LogoutProvider {
		s.IDToken = raw
	}

	tok, err := a.encode(s)
	if err != nil {
		a.fail(w, r, http.StatusInternalServerError, err)
		return
	}
	a.setCookie(w, a.cfg.CookieName, tok, a.cfg.SessionTTL)

	a.log.Info("login", "sub", user.Subject, "email", user.Email)
	http.Redirect(w, r, a.base+f.Return, http.StatusFound)
}

func (a *Auth) userFrom(t *oidc.IDToken) (User, error) {
	var claims map[string]any
	if err := t.Claims(&claims); err != nil {
		return User{}, fmt.Errorf("id_token claims: %w", err)
	}

	u := User{
		Subject: t.Subject,
		Email:   str(claims["email"]),
		Name:    str(claims["name"]),
	}
	if u.Name == "" {
		u.Name = str(claims["preferred_username"])
	}
	if u.Name == "" {
		u.Name = u.Email
	}
	u.Groups = claimValues(claims, a.cfg.GroupsClaim)

	// Which claims arrived, and what came out of the configured one. This is
	// the log line that answers "why am I in none of the permitted groups"
	// without a rebuild — the shape and the name of the group claim differ per
	// provider, and the token is the only place that says which you have.
	a.log.Debug("id_token claims",
		"sub", t.Subject,
		"claims", slices.Sorted(maps.Keys(claims)),
		"groups_claim", a.cfg.GroupsClaim,
		"groups", u.Groups,
	)

	return u, nil
}

// authorize is the difference between "the IdP knows you" and "you may read
// the logs". Without allowed_groups, any account in the directory qualifies.
func (a *Auth) authorize(u User) error {
	if len(a.cfg.AllowedGroups) == 0 {
		return nil
	}
	for _, g := range u.Groups {
		if slices.Contains(a.cfg.AllowedGroups, g) {
			return nil
		}
	}
	// Names the claim it read and what it found there. The usual cause is not
	// that the account is in the wrong group but that the groups never arrived:
	// a provider that puts them somewhere else, or a token that carries none.
	who := u.Email
	if who == "" {
		who = u.Subject
	}
	found := "no groups at all"
	if len(u.Groups) > 0 {
		found = fmt.Sprintf("groups %v", u.Groups)
	}
	return fmt.Errorf("account %q has %s from claim %q, and none of them are in allowed_groups %v",
		who, found, a.cfg.GroupsClaim, a.cfg.AllowedGroups)
}

// logout always drops our session. Whether it also ends the IdP session is a
// deployment decision, not ours to make:
//
//   - local (the default): the IdP session survives, so signing back in is one
//     click with no prompt. That is the SSO contract, and it leaves every other
//     app on the issuer alone.
//
//   - provider: RP-initiated logout, ending the IdP session too — and therefore
//     signing the user out of every app on that IdP. A large blast radius for a
//     button in a log viewer, so it is opt-in.
func (a *Auth) logout(w http.ResponseWriter, r *http.Request) {
	s, hadSession := a.sessionFull(r)
	a.clearCookie(w, a.cfg.CookieName)

	out := map[string]string{}

	a.mu.RLock()
	logoutURL := a.logoutURL
	a.mu.RUnlock()

	if a.cfg.Logout == LogoutProvider && logoutURL != "" && hadSession {
		u, err := url.Parse(logoutURL)
		if err == nil {
			q := u.Query()
			// id_token_hint tells the provider whose session to end. Most
			// providers require it, and it is what stops end_session_endpoint
			// being an unauthenticated logout-CSRF for anyone with the link.
			if s.IDToken != "" {
				q.Set("id_token_hint", s.IDToken)
			}
			q.Set("client_id", a.cfg.ClientID)
			if a.cfg.PostLogoutRedirectURL != "" {
				q.Set("post_logout_redirect_uri", a.cfg.PostLogoutRedirectURL)
			}
			u.RawQuery = q.Encode()
			out["provider_logout_url"] = u.String()
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// me answers "who am I", including "nobody".
//
// It reads the cookie itself rather than the request context: /auth/* is mounted
// outside the auth middleware — it must be, or logging in would require being
// logged in — so nothing has populated the context here. Taking the user from
// the context would make this endpoint answer 401 even for a perfectly valid
// session, which is exactly what it did until it was tested end to end.
func (a *Auth) me(w http.ResponseWriter, r *http.Request) {
	u, ok := a.session(r)
	if !ok {
		a.unauthorized(w)
		return
	}
	writeJSON(w, http.StatusOK, u)
}

// session reads and verifies the session cookie, if there is one.
func (a *Auth) session(r *http.Request) (User, bool) {
	s, ok := a.sessionFull(r)
	return s.User, ok
}

// sessionFull also yields the ID token, which only logout needs.
func (a *Auth) sessionFull(r *http.Request) (session, bool) {
	c, err := r.Cookie(a.cfg.CookieName)
	if err != nil {
		return session{}, false
	}
	s, err := a.decode(c.Value)
	if err != nil {
		return session{}, false
	}
	return s, true
}

// Middleware attaches the session to the request, and rejects requests without
// one. The SPA shell itself is served unauthenticated — it is only JavaScript,
// and it asks /api/auth/me who it is talking to before it shows anything.
func (a *Auth) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, ok := a.session(r)
		if !ok {
			// An expired or tampered cookie is cleared, so the browser stops
			// resending it on every request.
			if _, err := r.Cookie(a.cfg.CookieName); err == nil {
				a.clearCookie(w, a.cfg.CookieName)
			}
			a.unauthorized(w)
			return
		}
		next.ServeHTTP(w, r.WithContext(WithUser(r.Context(), u)))
	})
}

func (a *Auth) unauthorized(w http.ResponseWriter) {
	writeJSON(w, http.StatusUnauthorized, map[string]string{
		"error":     "not authenticated",
		"login_url": a.base + "/api/auth/login",
	})
}

// WithUser / UserFrom carry the authenticated user on the request context.
func WithUser(ctx context.Context, u User) context.Context {
	return context.WithValue(ctx, ctxKey{}, u)
}

func UserFrom(ctx context.Context) (User, bool) {
	u, ok := ctx.Value(ctxKey{}).(User)
	return u, ok
}

// --- helpers ----------------------------------------------------------------

func (a *Auth) decodeFlow(token string) (flow, error) {
	var f flow
	body, sig, ok := strings.Cut(token, ".")
	// Constant time, as for the session cookie: both are signed with the same key.
	if !ok || !hmac.Equal([]byte(sig), []byte(a.sign(body))) {
		return f, errors.New("bad login state")
	}
	payload, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return f, errors.New("bad login state")
	}
	return f, json.Unmarshal(payload, &f)
}

// safeReturn keeps the post-login redirect inside this app. An open redirect
// here would let a crafted login link bounce the user to an attacker's page
// wearing our domain.
//
// The path it returns is relative to base_path, which the caller prepends. A
// return_to that ALREADY carries the base — an older client, or somebody
// building the URL by hand from what the address bar showed — would otherwise
// come back to /logs/logs/, so the duplicate prefix is stripped here rather
// than being anyone else's problem.
func (a *Auth) safeReturn(p string) string {
	if p == "" || !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") {
		return "/"
	}
	// Browsers read a backslash as a slash, so /\evil.example is //evil.example;
	// and they strip tabs and newlines from URLs, so /<TAB>/evil.example is too.
	// Neither has any business in a path of ours.
	if strings.ContainsFunc(p, func(r rune) bool { return r == '\\' || r < 0x20 || r == 0x7f }) {
		return "/"
	}
	if a.base != "" {
		if p == a.base {
			return "/"
		}
		if after, found := strings.CutPrefix(p, a.base+"/"); found {
			return "/" + after
		}
	}
	return p
}

func randString() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand failing is not a condition we can carry on through
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// claimValues reads group or role names out of an id_token claim named by
// auth.groups_claim.
//
// Two things vary between providers, and both have to be configuration rather
// than assumptions, or vlui only works with the provider it was written
// against:
//
//   - WHERE the names live. A flat "groups" for most; Zitadel puts roles under
//     "urn:zitadel:iam:org:project:roles"; Keycloak nests client roles at
//     "resource_access.<client>.roles". A dotted path walks nested objects, and
//     an exact key is tried FIRST so a claim whose own name contains a dot
//     still resolves.
//
//   - WHAT SHAPE they are in. An array of strings for most; Zitadel uses an
//     OBJECT whose KEYS are the role names and whose values describe which
//     organisation granted them; a lone string for a provider with one group.
//     Reading only arrays is what made a Zitadel token look like an account in
//     no groups at all.
func claimValues(claims map[string]any, path string) []string {
	if path == "" {
		return nil
	}
	v, ok := claimAt(claims, path)
	if !ok {
		return nil
	}
	return asStrings(v)
}

func asStrings(v any) []string {
	switch t := v.(type) {
	case []any:
		out := make([]string, 0, len(t))
		for _, x := range t {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out

	case map[string]any:
		// Zitadel's shape: the keys are the role names. Sorted, so a log line
		// and an error message read the same way twice running.
		return slices.Sorted(maps.Keys(t))

	case string:
		// One group, not a list to be split: a name may legitimately contain a
		// space or a comma, and guessing a separator would corrupt it.
		if t == "" {
			return nil
		}
		return []string{t}
	}
	return nil
}

// fail writes an error response. As in the api package, a 5xx withholds its
// cause: a failed token exchange returns whatever the IdP said, which can quote
// our own request — client id and all — back at us. The 4xx messages here
// ("state mismatch", "nonce mismatch", "provider refused: …") are ours and are
// about this login attempt, so a user who cannot sign in still learns which step
// broke.
func (a *Auth) fail(w http.ResponseWriter, r *http.Request, code int, err error) {
	id := middleware.GetReqID(r.Context())
	a.log.Warn("auth failed", "path", r.URL.Path, "code", code, "request_id", id, "err", err)

	if code >= 500 {
		writeJSON(w, code, map[string]string{"error": "internal error", "request_id": id})
		return
	}
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"error":"encode"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write(b)
}
