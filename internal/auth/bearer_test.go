package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
)

// idp is a provider that issues tokens the way uauth does: access tokens typed
// at+jwt, with the issuer as audience and no roles; roles only at userinfo.
// Like any conformant provider, its userinfo accepts only access tokens it
// issued.
type idp struct {
	url string
	key *rsa.PrivateKey // what tokens are signed with

	published atomic.Pointer[rsa.PublicKey] // what /keys serves, as k1
	gate      atomic.Pointer[chan struct{}] // when set, /keys waits for it to close
	keysFail  atomic.Bool                   // when set, /keys answers 503
	issued    sync.Map                      // access tokens minted, for userinfo

	userinfo atomic.Int32 // calls
	keys     atomic.Int32 // JWKS fetches
	roles    []string     // what userinfo answers

	// infoStatus, when set, is what userinfo answers instead; info replaces
	// its document.
	infoStatus int
	info       map[string]any
	// infoType, when set, is the Content-Type userinfo answers with.
	infoType string
}

func newIDP(t *testing.T) *idp {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &idp{key: key, roles: []string{"devs"}}
	p.published.Store(&key.PublicKey)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/keys":
			p.keys.Add(1)
			if g := p.gate.Load(); g != nil {
				<-*g
			}
			if p.keysFail.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
				{Key: p.published.Load(), KeyID: "k1", Algorithm: "RS256", Use: "sig"},
			}})
		case "/keys-down":
			p.keys.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		case "/userinfo-revoked":
			w.WriteHeader(http.StatusUnauthorized)
		case "/userinfo":
			p.userinfo.Add(1)
			tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if _, minted := p.issued.Load(tok); !ok || !minted {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if p.infoStatus != 0 {
				w.WriteHeader(p.infoStatus)
				return
			}
			if p.infoType != "" {
				w.Header().Set("Content-Type", p.infoType)
				_, _ = w.Write([]byte("eyJhbGciOiJSUzI1NiJ9.e30.sig"))
				return
			}
			doc := p.info
			if doc == nil {
				doc = map[string]any{"sub": "alice", "roles": p.roles, "preferred_username": "alice"}
			}
			_ = json.NewEncoder(w).Encode(doc)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	p.url = srv.URL
	return p
}

func (p *idp) sign(t *testing.T, typ string, claims map[string]any) string {
	t.Helper()
	opts := (&jose.SignerOptions{}).WithType(jose.ContentType(typ)).WithHeader("kid", "k1")
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: p.key}, opts)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(claims)
	jws, err := s.Sign(b)
	if err != nil {
		t.Fatal(err)
	}
	out, err := jws.CompactSerialize()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// access mints a uauth-shaped access token; extra overrides its claims.
func (p *idp) access(t *testing.T, extra map[string]any) string {
	return p.accessTyped(t, "at+jwt", extra)
}

// accessTyped is access with another JOSE typ, as providers that do not follow
// RFC 9068 issue them.
func (p *idp) accessTyped(t *testing.T, typ string, extra map[string]any) string {
	c := map[string]any{
		"iss": p.url, "sub": "alice", "aud": p.url, "client_id": "vlui-mcp",
		"scope": "openid profile", "iat": time.Now().Unix(), "exp": time.Now().Add(10 * time.Minute).Unix(),
	}
	for k, v := range extra {
		c[k] = v
	}
	tok := p.sign(t, typ, c)
	p.issued.Store(tok, true)
	return tok
}

func bearerAuth(t *testing.T, p *idp, edit func(*Config)) *Auth {
	t.Helper()
	cfg := Config{
		Enabled:      true,
		Issuer:       p.url,
		ClientID:     "vlui",
		RedirectURL:  "https://logs.example/api/auth/callback",
		CookieSecret: secret,
		AuthURL:      p.url + "/authorize",
		TokenURL:     p.url + "/token",
		JWKSURL:      p.url + "/keys",
		UserInfoURL:  p.url + "/userinfo",
		GroupsClaim:  "roles",
		MCP: MCPConfig{
			Enabled:     true,
			ResourceURL: "https://logs.example/mcp",
			ClientIDs:   []string{"vlui-mcp"},
		},
	}
	if edit != nil {
		edit(&cfg)
	}
	a, err := New(context.Background(), cfg, "", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// callMCP sends token to a handler behind BearerMiddleware, which reports the
// user it was given.
func callMCP(t *testing.T, a *Auth, token string) (*httptest.ResponseRecorder, User) {
	t.Helper()
	var got User
	h := a.BearerMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = UserFrom(r.Context())
	}))
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec, got
}

func TestBearerWithoutTokenPointsAtTheMetadata(t *testing.T) {
	a := bearerAuth(t, newIDP(t), nil)
	rec, _ := callMCP(t, a, "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d", rec.Code)
	}
	want := `Bearer resource_metadata="https://logs.example/.well-known/oauth-protected-resource/mcp"`
	if got := rec.Header().Get("WWW-Authenticate"); got != want {
		t.Errorf("WWW-Authenticate %q, want %q", got, want)
	}
}

func TestBearerMetadataNamesTheIssuer(t *testing.T) {
	p := newIDP(t)
	a := bearerAuth(t, p, nil)
	rec := httptest.NewRecorder()
	a.ProtectedResourceMetadata(rec, httptest.NewRequest(http.MethodGet, MetadataPath, nil))

	var doc struct {
		Resource string   `json:"resource"`
		Servers  []string `json:"authorization_servers"`
		Scopes   []string `json:"scopes_supported"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Resource != "https://logs.example/mcp" || len(doc.Servers) != 1 || doc.Servers[0] != p.url {
		t.Errorf("metadata %+v", doc)
	}
	// uauth refuses an authorization request without openid.
	if len(doc.Scopes) == 0 || doc.Scopes[0] != "openid" {
		t.Errorf("scopes %v must include openid", doc.Scopes)
	}
}

// A uauth token: no roles in it, so they come from userinfo — once per token.
func TestBearerReadsRolesFromUserinfoOnce(t *testing.T) {
	p := newIDP(t)
	a := bearerAuth(t, p, nil)
	tok := p.access(t, nil)

	for range 3 {
		rec, u := callMCP(t, a, tok)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body)
		}
		if u.Subject != "alice" || u.Name != "alice" || len(u.Groups) != 1 || u.Groups[0] != "devs" {
			t.Fatalf("user %+v", u)
		}
	}
	if n := p.userinfo.Load(); n != 1 {
		t.Errorf("userinfo called %d times, want 1", n)
	}
}

// Roles and a name in the token itself: no userinfo call.
func TestBearerTakesRolesFromTheToken(t *testing.T) {
	p := newIDP(t)
	a := bearerAuth(t, p, nil)
	rec, u := callMCP(t, a, p.access(t, map[string]any{"roles": []string{"ops"}, "email": "alice@example.com"}))
	if rec.Code != http.StatusOK || len(u.Groups) != 1 || u.Groups[0] != "ops" {
		t.Fatalf("status %d, user %+v", rec.Code, u)
	}
	if n := p.userinfo.Load(); n != 0 {
		t.Errorf("userinfo called %d times, want 0", n)
	}
}

func TestBearerRefusals(t *testing.T) {
	p := newIDP(t)
	now := time.Now()

	idToken := p.sign(t, "JWT", map[string]any{
		"iss": p.url, "sub": "alice", "aud": "vlui-mcp", "azp": "vlui-mcp",
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	})

	cases := []struct {
		name  string
		token string
		edit  func(*Config)
	}{
		// Same keys, same issuer: only typ tells them apart.
		{"an ID token", idToken, nil},
		// uauth gives every client's token aud=issuer; client_id is the check.
		{"another application's token", p.access(t, map[string]any{"client_id": "yeti-admin"}), nil},
		{"expired", p.access(t, map[string]any{"exp": now.Add(-time.Minute).Unix()}), nil},
		{"another issuer", p.access(t, map[string]any{"iss": "https://evil.example"}), nil},
		{"tampered", p.access(t, nil) + "x", nil},
		{"not a JWT", "opaque-token", nil},
		{"wrong audience", p.access(t, nil), func(c *Config) { c.MCP.Audience = "123456" }},
	}
	for _, c := range cases {
		a := bearerAuth(t, p, c.edit)
		rec, _ := callMCP(t, a, c.token)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", c.name, rec.Code)
			continue
		}
		if h := rec.Header().Get("WWW-Authenticate"); !strings.Contains(h, `error="invalid_token"`) {
			t.Errorf("%s: WWW-Authenticate %q", c.name, h)
		}
	}
}

func TestBearerAudienceWhenConfigured(t *testing.T) {
	p := newIDP(t)
	a := bearerAuth(t, p, func(c *Config) { c.MCP.Audience = "123456" })
	rec, _ := callMCP(t, a, p.access(t, map[string]any{"aud": []string{"123456", "vlui-mcp"}}))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
}

func TestBearerHonoursAllowedGroups(t *testing.T) {
	p := newIDP(t)
	a := bearerAuth(t, p, func(c *Config) { c.AllowedGroups = []string{"ops"} })
	rec, _ := callMCP(t, a, p.access(t, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403", rec.Code)
	}
	// A plain 403: insufficient_scope would have the client sign in again for
	// more scopes, which cannot put anyone in a group.
	if h := rec.Header().Get("WWW-Authenticate"); h != "" {
		t.Errorf("WWW-Authenticate %q, want none", h)
	}
	if !strings.Contains(rec.Body.String(), "allowed_groups") {
		t.Errorf("body %s does not say why", rec.Body)
	}
}

// The groups are not echoed back: a directory account has hundreds, and a
// header that size is a 502 from the proxy in front instead of a 403.
func TestBearerRefusalDoesNotGrowWithTheGroups(t *testing.T) {
	p := newIDP(t)
	for i := range 500 {
		p.roles = append(p.roles, fmt.Sprintf("group-%04d-0000-0000-0000-000000000000", i))
	}
	a := bearerAuth(t, p, func(c *Config) { c.AllowedGroups = []string{"ops"} })
	rec, _ := callMCP(t, a, p.access(t, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403", rec.Code)
	}
	size := rec.Body.Len()
	for _, v := range rec.Header() {
		for _, s := range v {
			size += len(s)
		}
	}
	if size > 1024 {
		t.Errorf("the refusal is %d bytes", size)
	}
}

func TestBearerSchemeIsCaseInsensitive(t *testing.T) {
	p := newIDP(t)
	a := bearerAuth(t, p, nil)
	tok := p.access(t, nil)
	for _, scheme := range []string{"bearer", "BEARER", "Bearer"} {
		h := a.BearerMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		req.Header.Set("Authorization", scheme+" "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status %d", scheme, rec.Code)
		}
	}
}

// An IdP that does not answer says nothing about the token: 503, so the client
// retries rather than discarding a good token and signing everyone in again.
func TestBearerIdPOutageIsNotAnInvalidToken(t *testing.T) {
	cases := []struct {
		name string
		edit func(*idp, *Config)
	}{
		{"userinfo 502", func(p *idp, _ *Config) { p.infoStatus = http.StatusBadGateway }},
		{"userinfo unreachable", func(_ *idp, c *Config) { c.UserInfoURL = "http://127.0.0.1:1/userinfo" }},
		// Pins go-oidc's "fetching keys" wording, which is how this is told
		// apart from a bad signature.
		{"JWKS 502", func(p *idp, c *Config) { c.JWKSURL = p.url + "/keys-down" }},
	}
	for _, c := range cases {
		p := newIDP(t)
		a := bearerAuth(t, p, func(cfg *Config) { c.edit(p, cfg) })
		rec, _ := callMCP(t, a, p.access(t, nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: status %d, want 503 (%s)", c.name, rec.Code, rec.Body)
		}
		if h := rec.Header().Get("WWW-Authenticate"); strings.Contains(h, "invalid_token") {
			t.Errorf("%s: told the client its token is invalid: %q", c.name, h)
		}
	}
}

// OIDC Core §5.3.2: userinfo about someone else is not this user's profile.
func TestBearerRefusesUserinfoAboutAnotherSubject(t *testing.T) {
	p := newIDP(t)
	p.info = map[string]any{"sub": "mallory", "roles": []string{"root"}}
	a := bearerAuth(t, p, nil)
	if rec, _ := callMCP(t, a, p.access(t, nil)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", rec.Code)
	}
}

// The token has the parent object, only userinfo has the leaf: groups must
// come from userinfo's document, not be lost in a merge by top-level key.
func TestBearerNestedGroupsFromUserinfo(t *testing.T) {
	p := newIDP(t)
	p.info = map[string]any{"sub": "alice", "realm_access": map[string]any{"roles": []string{"sre"}}}
	a := bearerAuth(t, p, func(c *Config) { c.GroupsClaim = "realm_access.roles" })
	rec, u := callMCP(t, a, p.access(t, map[string]any{"realm_access": map[string]any{}}))
	if rec.Code != http.StatusOK || len(u.Groups) != 1 || u.Groups[0] != "sre" {
		t.Fatalf("status %d, user %+v", rec.Code, u)
	}
}

// No groups claim and nowhere to ask: the user is in no groups. That passes
// where groups are not used, and fails closed where they are.
func TestBearerWithoutAnySourceOfGroups(t *testing.T) {
	p := newIDP(t)
	a := bearerAuth(t, p, func(c *Config) { c.UserInfoURL = "" })
	rec, u := callMCP(t, a, p.access(t, nil))
	if rec.Code != http.StatusOK || len(u.Groups) != 0 {
		t.Fatalf("status %d, user %+v", rec.Code, u)
	}
	a = bearerAuth(t, p, func(c *Config) { c.UserInfoURL = ""; c.AllowedGroups = []string{"devs"} })
	if rec, _ := callMCP(t, a, p.access(t, nil)); rec.Code != http.StatusForbidden {
		t.Fatalf("with allowed_groups: status %d, want 403", rec.Code)
	}
}

func TestMetadataRootPathFollowsRFC9728(t *testing.T) {
	a := testAuth(t, "/errors")
	if got, want := a.MetadataRootPath(), "/.well-known/oauth-protected-resource/errors/mcp"; got != want {
		t.Errorf("%s, want %s", got, want)
	}
}

// A user removed or disabled at the provider: userinfo refuses the token.
func TestBearerRefusedByUserinfo(t *testing.T) {
	p := newIDP(t)
	a := bearerAuth(t, p, func(c *Config) { c.UserInfoURL = p.url + "/userinfo-revoked" })
	rec, _ := callMCP(t, a, p.access(t, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", rec.Code)
	}
}

// Only 401 and 403 from userinfo say the token is refused. A wrong
// userinfo_url, or an answer vlui cannot read, is the operator's to fix: a 401
// would have every agent throw its token away and sign in again, and a 503
// would have them retry forever.
func TestBearerUserinfoMisconfiguration(t *testing.T) {
	cases := []struct {
		name string
		edit func(*idp, *Config)
	}{
		{"userinfo_url 404", func(p *idp, c *Config) { c.UserInfoURL = p.url + "/gone" }},
		{"signed userinfo", func(p *idp, _ *Config) { p.infoType = "application/jwt" }},
		{"userinfo not JSON", func(p *idp, _ *Config) { p.infoType = "text/html" }},
	}
	for _, c := range cases {
		p := newIDP(t)
		var got []string
		a := bearerAuth(t, p, func(cfg *Config) { c.edit(p, cfg) })
		a.OnBearer = func(r string) { got = append(got, r) }
		rec, _ := callMCP(t, a, p.access(t, nil))
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("%s: status %d, want 500 (%s)", c.name, rec.Code, rec.Body)
		}
		if h := rec.Header().Get("WWW-Authenticate"); h != "" {
			t.Errorf("%s: WWW-Authenticate %q", c.name, h)
		}
		if len(got) != 1 || got[0] != BearerIdPError {
			t.Errorf("%s: counted %v, want [%s]", c.name, got, BearerIdPError)
		}
	}
}

// Anyone can POST /mcp. A forged token signed with some other key, under a key
// id the issuer does publish, must not send vlui to the IdP for its keys each
// time — which an IdP that throttles would turn into 503s, counted as outages.
func TestBearerForgedTokensDoNotRefetchKeys(t *testing.T) {
	p := newIDP(t)
	a := bearerAuth(t, p, nil)
	if rec, _ := callMCP(t, a, p.access(t, map[string]any{"roles": []string{"ops"}, "email": "a@x"})); rec.Code != http.StatusOK {
		t.Fatalf("a good token: status %d: %s", rec.Code, rec.Body)
	}

	forger := newIDP(t) // a different key, signing as k1 under the real issuer
	for range 20 {
		tok := forger.sign(t, "at+jwt", map[string]any{
			"iss": p.url, "sub": "mallory", "aud": p.url, "client_id": "vlui-mcp",
			"iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(),
		})
		if rec, _ := callMCP(t, a, tok); rec.Code != http.StatusUnauthorized {
			t.Fatalf("a forged token: status %d, want 401", rec.Code)
		}
	}
	if n := p.keys.Load(); n != 1 {
		t.Errorf("JWKS fetched %d times, want 1", n)
	}
}

// A key id never seen does fetch the keys — that is how a rotation is picked
// up — but no more than once per keysRefreshMin, however many tokens ask.
func TestBearerUnknownKeyIDsFetchAtMostOncePerInterval(t *testing.T) {
	p := newIDP(t)
	a := bearerAuth(t, p, nil)
	for i := range 20 {
		opts := (&jose.SignerOptions{}).WithType("at+jwt").WithHeader("kid", fmt.Sprintf("rotated-%d", i))
		s, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: p.key}, opts)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(map[string]any{"iss": p.url, "sub": "alice", "client_id": "vlui-mcp", "exp": time.Now().Add(time.Minute).Unix()})
		jws, _ := s.Sign(b)
		tok, _ := jws.CompactSerialize()
		if rec, _ := callMCP(t, a, tok); rec.Code != http.StatusUnauthorized {
			t.Fatalf("status %d, want 401", rec.Code)
		}
	}
	if n := p.keys.Load(); n != 1 {
		t.Errorf("JWKS fetched %d times, want 1", n)
	}

	// And an IdP that is down is asked once per interval too, not once a call.
	down := newIDP(t)
	a = bearerAuth(t, down, func(c *Config) { c.JWKSURL = down.url + "/keys-down" })
	for range 10 {
		if rec, _ := callMCP(t, a, down.access(t, nil)); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status %d, want 503", rec.Code)
		}
	}
	if n := down.keys.Load(); n != 1 {
		t.Errorf("a down JWKS was asked %d times, want 1", n)
	}
}

// The session cookie is the browser's credential; /mcp takes tokens only, so a
// cookie that would let the UI in does not let an agent in.
func TestBearerIgnoresAValidSessionCookie(t *testing.T) {
	p := newIDP(t)
	a := bearerAuth(t, p, nil)
	val, err := a.encode(session{User: User{Subject: "alice"}, Expires: time.Now().Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	h := a.BearerMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.AddCookie(&http.Cookie{Name: a.cfg.CookieName, Value: val})
	if _, ok := a.session(req); !ok {
		t.Fatal("the cookie is not one the UI would accept, so this proves nothing")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status %d, want 401", rec.Code)
	}
}

func TestMCPConfigValidation(t *testing.T) {
	base := Config{
		Issuer: "https://idp.example", ClientID: "vlui", RedirectURL: "https://e.example/cb",
		MCP: MCPConfig{Enabled: true, ResourceURL: "https://e.example/mcp", ClientIDs: []string{"m"}},
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("valid config refused: %v", err)
	}
	noClients := base
	noClients.MCP.ClientIDs = nil
	if err := noClients.Validate(); err == nil || !strings.Contains(err.Error(), "client_ids") {
		t.Errorf("no client_ids: %v", err)
	}
	blank := base
	blank.MCP.ClientIDs = []string{"m", " "}
	if err := blank.Validate(); err == nil || !strings.Contains(err.Error(), "client_ids[1] is empty") {
		t.Errorf("an empty client id: %v", err)
	}
	relative := base
	relative.MCP.ResourceURL = "/mcp"
	if err := relative.Validate(); err == nil || !strings.Contains(err.Error(), "resource_url") {
		t.Errorf("relative resource_url: %v", err)
	}
}

// The control for "an ID token" above, and what replaces the typ check when
// it is off. Without it nothing in the token tells an ID token from an access
// token, so every token is put to userinfo, which accepts access tokens only.
func TestWithoutTheTypCheckUserinfoTellsTokensApart(t *testing.T) {
	p := newIDP(t)
	off := false
	a := bearerAuth(t, p, func(c *Config) { c.MCP.RequireATJWT = &off })

	idToken := p.sign(t, "JWT", map[string]any{
		"iss": p.url, "sub": "alice", "aud": "vlui-mcp", "azp": "vlui-mcp", "nonce": "n",
		"email": "alice@example.com", "name": "Alice", // nothing for userinfo to fill in, either
		"roles": []string{"ops"}, // groups in the token: no reason to ask userinfo, but it is asked
		"iat":   time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	})
	if rec, _ := callMCP(t, a, idToken); rec.Code != http.StatusUnauthorized {
		t.Fatalf("an ID token: status %d, want 401 (%s)", rec.Code, rec.Body)
	}

	// An access token from a provider that types it plain JWT passes, and
	// keeps the groups it carries.
	rec, u := callMCP(t, a, p.accessTyped(t, "JWT", map[string]any{"roles": []string{"ops"}}))
	if rec.Code != http.StatusOK || len(u.Groups) != 1 || u.Groups[0] != "ops" {
		t.Fatalf("an access token: status %d, user %+v (%s)", rec.Code, u, rec.Body)
	}

	// Off, with nowhere to check, nothing could tell them apart: refused as
	// a configuration error, not waved through.
	a = bearerAuth(t, p, func(c *Config) { c.MCP.RequireATJWT = &off; c.UserInfoURL = "" })
	if rec, _ := callMCP(t, a, p.accessTyped(t, "JWT", map[string]any{"roles": []string{"ops"}})); rec.Code != http.StatusInternalServerError {
		t.Fatalf("no userinfo: status %d, want 500", rec.Code)
	}
}

// Zitadel: roles in the token, but no email or name. Userinfo is asked for
// the profile only; the groups still come from the token.
func TestBearerReadsTheProfileFromUserinfoWhenTheTokenNamesNoOne(t *testing.T) {
	p := newIDP(t)
	p.info = map[string]any{"sub": "alice", "email": "alice@example.com", "name": "Alice", "roles": []string{"root"}}
	a := bearerAuth(t, p, nil)
	tok := p.access(t, map[string]any{"roles": []string{"ops"}})
	for range 2 {
		rec, u := callMCP(t, a, tok)
		if rec.Code != http.StatusOK || u.Email != "alice@example.com" || u.Name != "Alice" || len(u.Groups) != 1 || u.Groups[0] != "ops" {
			t.Fatalf("status %d, user %+v", rec.Code, u)
		}
		if u.Email != "alice@example.com" {
			t.Fatalf("email %q", u.Email)
		}
	}
	if n := p.userinfo.Load(); n != 1 {
		t.Errorf("userinfo called %d times, want 1", n)
	}

	// A token that names the user needs no call.
	p.userinfo.Store(0)
	if rec, u := callMCP(t, a, p.access(t, map[string]any{"roles": []string{"ops"}, "email": "a@x"})); rec.Code != http.StatusOK || u.Email != "a@x" {
		t.Fatalf("status %d, user %+v", rec.Code, u)
	}
	if n := p.userinfo.Load(); n != 0 {
		t.Errorf("userinfo called %d times for a token with an email, want 0", n)
	}
}

// The profile is cosmetic: the IdP being down, or answering without a sub,
// leaves the user nameless rather than refusing a token that passed,
// and that user is cached only briefly so the name is asked for again.
func TestBearerProfileLookupIsBestEffort(t *testing.T) {
	cases := []struct {
		name string
		edit func(*idp)
	}{
		{"userinfo 502", func(p *idp) { p.infoStatus = http.StatusBadGateway }},
		{"no sub", func(p *idp) { p.info = map[string]any{"email": "mallory@example.com"} }},
	}
	for _, c := range cases {
		p := newIDP(t)
		c.edit(p)
		a := bearerAuth(t, p, nil)
		tok := p.access(t, map[string]any{"roles": []string{"ops"}})
		rec, u := callMCP(t, a, tok)
		if rec.Code != http.StatusOK || u.Subject != "alice" || u.Name != "" || u.Email != "" || len(u.Groups) != 1 {
			t.Errorf("%s: status %d, user %+v", c.name, rec.Code, u)
		}
		if until := a.tokens.m[tokenKey(tok)].until; time.Until(until) > profileRetry {
			t.Errorf("%s: nameless user cached for %s, want at most %s", c.name, time.Until(until).Round(time.Second), profileRetry)
		}
	}

	// A good answer that just has no name in it is cached as usual.
	p := newIDP(t)
	p.info = map[string]any{"sub": "alice"}
	a := bearerAuth(t, p, nil)
	tok := p.access(t, map[string]any{"roles": []string{"ops"}})
	if rec, u := callMCP(t, a, tok); rec.Code != http.StatusOK || u.Subject != "alice" || u.Name != "" {
		t.Fatalf("nameless answer: status %d, user %+v", rec.Code, u)
	}
	if until := a.tokens.m[tokenKey(tok)].until; time.Until(until) <= profileRetry {
		t.Errorf("nameless answer cached for only %s", time.Until(until).Round(time.Second))
	}
}

// The IdP refusing the token, or answering about someone else, refuses it —
// asked for a name or not.
func TestBearerProfileLookupRefusals(t *testing.T) {
	cases := []struct {
		name string
		edit func(*idp)
	}{
		{"userinfo 401", func(p *idp) { p.infoStatus = http.StatusUnauthorized }},
		{"userinfo 403", func(p *idp) { p.infoStatus = http.StatusForbidden }},
		{"another subject", func(p *idp) { p.info = map[string]any{"sub": "mallory", "email": "mallory@example.com"} }},
	}
	for _, c := range cases {
		p := newIDP(t)
		c.edit(p)
		a := bearerAuth(t, p, nil)
		if rec, _ := callMCP(t, a, p.access(t, map[string]any{"roles": []string{"ops"}})); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", c.name, rec.Code)
		}
	}
}

// keysOf is the access key set of a, to age it as time would.
func keysOf(t *testing.T, a *Auth) *accessKeys {
	t.Helper()
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.accessKeys == nil {
		t.Fatal("no access key set")
	}
	return a.accessKeys
}

func (k *accessKeys) age(d time.Duration) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.fetched = k.fetched.Add(-d)
	k.good = k.good.Add(-d)
}

func goodToken(t *testing.T, p *idp) string {
	return p.access(t, map[string]any{"roles": []string{"ops"}, "email": "a@x", "jti": rand.Text()})
}

// A rotation that keeps the key id: the new key fails against the cached one,
// and is fetched — rate-limited, as for any failure.
func TestBearerPicksUpARotationUnderTheSameKeyID(t *testing.T) {
	p := newIDP(t)
	a := bearerAuth(t, p, nil)
	if rec, _ := callMCP(t, a, goodToken(t, p)); rec.Code != http.StatusOK {
		t.Fatalf("before: status %d", rec.Code)
	}

	next, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p.key = next
	p.published.Store(&next.PublicKey)
	keysOf(t, a).age(keysRefreshMin)

	if rec, _ := callMCP(t, a, goodToken(t, p)); rec.Code != http.StatusOK {
		t.Fatalf("after the rotation: status %d (%s)", rec.Code, rec.Body)
	}
	if n := p.keys.Load(); n != 2 {
		t.Errorf("JWKS fetched %d times, want 2", n)
	}
}

// A key the IdP withdraws stops being trusted once the keys are old, even if
// every token keeps naming it and none ever fails.
func TestBearerStopsTrustingAWithdrawnKey(t *testing.T) {
	p := newIDP(t)
	a := bearerAuth(t, p, nil)
	old := p.key
	if rec, _ := callMCP(t, a, goodToken(t, p)); rec.Code != http.StatusOK {
		t.Fatalf("before: status %d", rec.Code)
	}

	next, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p.published.Store(&next.PublicKey) // old is withdrawn; tokens still signed with it
	ks := keysOf(t, a)
	ks.age(keysMaxAge + time.Minute)

	// The request that notices the age is not held up: it is judged by the
	// keys there are, and the fetch runs behind it.
	if rec, _ := callMCP(t, a, goodToken(t, p)); rec.Code != http.StatusOK {
		t.Fatalf("while refreshing: status %d", rec.Code)
	}
	deadline := time.Now().Add(5 * time.Second)
	for p.keys.Load() < 2 || !ks.fetching.TryLock() {
		if time.Now().After(deadline) {
			t.Fatal("the stale keys were never fetched again")
		}
		time.Sleep(10 * time.Millisecond)
	}
	ks.fetching.Unlock()

	p.key = old
	if rec, _ := callMCP(t, a, goodToken(t, p)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("a token signed with the withdrawn key: status %d, want 401", rec.Code)
	}
}

// The fetch is shared by every request until the next one, so the caller that
// started it hanging up must not leave everyone else with its cancellation.
func TestBearerKeyFetchOutlivesItsCaller(t *testing.T) {
	p := newIDP(t)
	a := bearerAuth(t, p, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := keysOf(t, a).refresh(ctx); err != nil {
		t.Fatalf("refresh with a cancelled caller: %v", err)
	}
	if rec, _ := callMCP(t, a, goodToken(t, p)); rec.Code != http.StatusOK {
		t.Fatalf("status %d (%s)", rec.Code, rec.Body)
	}
	if n := p.keys.Load(); n != 1 {
		t.Errorf("JWKS fetched %d times, want 1", n)
	}
}

// A slow JWKS endpoint holds up only the requests waiting for it: a token whose
// key is cached is checked while a fetch for an unknown key id hangs.
func TestBearerSlowKeyFetchDoesNotBlockKnownKeys(t *testing.T) {
	p := newIDP(t)
	a := bearerAuth(t, p, nil)
	if rec, _ := callMCP(t, a, goodToken(t, p)); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}

	gate := make(chan struct{})
	p.gate.Store(&gate)
	defer close(gate)
	keysOf(t, a).age(keysRefreshMin)

	unknown := func() string {
		opts := (&jose.SignerOptions{}).WithType("at+jwt").WithHeader("kid", "rotated")
		s, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: p.key}, opts)
		b, _ := json.Marshal(map[string]any{"iss": p.url, "sub": "alice", "client_id": "vlui-mcp", "exp": time.Now().Add(time.Minute).Unix()})
		jws, _ := s.Sign(b)
		tok, _ := jws.CompactSerialize()
		return tok
	}()
	go func() { _, _ = callMCP(t, a, unknown) }()
	for p.keys.Load() < 2 {
		time.Sleep(5 * time.Millisecond)
	}

	done := make(chan int, 1)
	go func() { rec, _ := callMCP(t, a, goodToken(t, p)); done <- rec.Code }()
	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Errorf("status %d", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a token with a cached key waited for the hanging fetch")
	}
}

// Stale keys stay stale while the IdP fails, so the refresh they start must be
// rate-limited like any other fetch: otherwise every request — forged ones
// included — asks the failing IdP again.
func TestBearerStaleKeysDoNotHammerAFailingIdP(t *testing.T) {
	p := newIDP(t)
	a := bearerAuth(t, p, nil)
	if rec, _ := callMCP(t, a, goodToken(t, p)); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	p.keysFail.Store(true)
	ks := keysOf(t, a)
	ks.age(keysMaxAge + time.Minute)

	forger := newIDP(t)
	for range 50 {
		tok := forger.sign(t, "at+jwt", map[string]any{
			"iss": p.url, "sub": "mallory", "client_id": "vlui-mcp", "exp": time.Now().Add(time.Minute).Unix(),
		})
		if rec, _ := callMCP(t, a, tok); rec.Code != http.StatusUnauthorized {
			t.Fatalf("a forged token: status %d, want 401", rec.Code)
		}
	}
	// Let any background fetch finish before counting.
	ks.fetching.Lock()
	ks.fetching.Unlock()
	if n := p.keys.Load(); n != 2 {
		t.Errorf("JWKS fetched %d times, want 2: the first, and one refresh of the stale keys", n)
	}

	// A valid token is still judged by the cached keys while the IdP is down.
	if rec, _ := callMCP(t, a, goodToken(t, p)); rec.Code != http.StatusOK {
		t.Errorf("a valid token during the outage: status %d", rec.Code)
	}
}
