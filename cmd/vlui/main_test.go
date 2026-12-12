package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yeti-switch/vlui/internal/api"
	"github.com/yeti-switch/vlui/internal/auth"
	"github.com/yeti-switch/vlui/internal/config"
	"github.com/yeti-switch/vlui/internal/vl"
)

func testRouter(t *testing.T, base string, mcp bool) *httptest.Server {
	t.Helper()
	body := `
base_path: "` + base + `"
victorialogs: {url: http://vl.test}
auth:
  enabled: true
  issuer: https://idp.test
  client_id: vlui
  redirect_url: http://logs.test` + base + `/api/auth/callback
  auth_url: https://idp.test/auth
  token_url: https://idp.test/token
  jwks_url: https://idp.test/jwks
  cookie_secret: 0123456789abcdef0123456789abcdef
`
	if mcp {
		body += "  mcp: {enabled: true, resource_url: \"http://logs.test" + base + "/mcp\", client_ids: [vlui-mcp]}\n"
	}
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}

	log := slog.New(slog.DiscardHandler)
	a, err := auth.New(context.Background(), cfg.Auth, cfg.BasePath, log)
	if err != nil {
		t.Fatal(err)
	}
	client := vl.New(vl.Options{URL: cfg.VictoriaLogs.URL, Timeout: cfg.VictoriaLogs.Timeout}, nil)
	srv := httptest.NewServer(router(cfg, api.New(cfg, client, a, nil, log, "test", ""), a, nil, log))
	t.Cleanup(srv.Close)
	return srv
}

func fetch(t *testing.T, method, url string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader("{}"))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	return res, string(b)
}

// /mcp answers by bearer token, tells an agent without one where to sign in,
// and is found under a base path as well as without one.
func TestMCPRoutes(t *testing.T) {
	for _, base := range []string{"", "/logs"} {
		srv := testRouter(t, base, true)

		res, body := fetch(t, "POST", srv.URL+base+"/mcp")
		if res.StatusCode != http.StatusUnauthorized {
			t.Errorf("base %q: POST /mcp = %d %.120s, want 401", base, res.StatusCode, body)
		}
		want := `Bearer resource_metadata="http://logs.test` + base + `/.well-known/oauth-protected-resource/mcp"`
		if got := res.Header.Get("WWW-Authenticate"); got != want {
			t.Errorf("base %q: WWW-Authenticate = %s, want %s", base, got, want)
		}

		// That a valid session cookie is no way in is tested where one can be
		// made: TestBearerIgnoresAValidSessionCookie in internal/auth.

		for _, path := range []string{
			base + "/.well-known/oauth-protected-resource/mcp",
			base + "/.well-known/oauth-protected-resource",
			// RFC 9728's own location: at the host root, the base path after it.
			"/.well-known/oauth-protected-resource" + base + "/mcp",
		} {
			res, body := fetch(t, "GET", srv.URL+path)
			if res.StatusCode != http.StatusOK ||
				!strings.Contains(body, `"resource":"http://logs.test`+base+`/mcp"`) ||
				!strings.Contains(body, `"authorization_servers":["https://idp.test"]`) {
				t.Errorf("base %q: GET %s = %d %.200s", base, path, res.StatusCode, body)
			}
		}

		// The rest of the app is where it was.
		if res, body := fetch(t, "GET", srv.URL+base+"/healthz"); res.StatusCode != 200 || !strings.Contains(body, "ok") {
			t.Errorf("base %q: /healthz = %d %s", base, res.StatusCode, body)
		}
		if res, body := fetch(t, "GET", srv.URL+base+"/api/config"); res.StatusCode != 401 || !strings.Contains(body, "login_url") {
			t.Errorf("base %q: /api/config = %d %s", base, res.StatusCode, body)
		}
	}
}

// Off is off: no endpoint, and no document saying there is one.
func TestMCPIsNotServedUnlessEnabled(t *testing.T) {
	srv := testRouter(t, "", false)

	if res, body := fetch(t, "POST", srv.URL+"/mcp"); res.StatusCode == http.StatusUnauthorized || res.Header.Get("WWW-Authenticate") != "" {
		t.Errorf("POST /mcp = %d %.120s with the endpoint off", res.StatusCode, body)
	}
	if res, body := fetch(t, "GET", srv.URL+"/.well-known/oauth-protected-resource/mcp"); strings.Contains(body, "authorization_servers") {
		t.Errorf("metadata served with the endpoint off: %d %.120s", res.StatusCode, body)
	}
}
