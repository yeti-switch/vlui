package api_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/yeti-switch/vlui/internal/api"
	"github.com/yeti-switch/vlui/internal/auth"
	"github.com/yeti-switch/vlui/internal/config"
	"github.com/yeti-switch/vlui/internal/vl"
)

// mcpCfg is toolCfg with every tool offered to agents.
func mcpCfg(upstream string) config.Config {
	cfg := toolCfg(upstream)
	for i := range cfg.Tools {
		cfg.Tools[i].MCPAllowed = true
	}
	return cfg
}

// mcpHandler is the endpoint with a user on the request, the way
// auth.BearerMiddleware leaves it; the token itself is tested in internal/auth.
func mcpHandler(t *testing.T, cfg config.Config, groups ...string) http.Handler {
	t.Helper()
	client := vl.New(vl.Options{URL: cfg.VictoriaLogs.URL, Timeout: cfg.VictoriaLogs.Timeout}, nil)
	h := api.New(cfg, client, nil, nil, slog.New(slog.DiscardHandler), "test", "").MCPHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := auth.User{Subject: "u1", Groups: groups}
		h.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
	})
}

// mcpSession connects a real MCP client as a user in groups.
func mcpSession(t *testing.T, cfg config.Config, groups ...string) *mcp.ClientSession {
	t.Helper()
	srv := httptest.NewServer(mcpHandler(t, cfg, groups...))
	t.Cleanup(srv.Close)

	client := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil)
	cs, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:             srv.URL,
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// callTool returns the text of the answer and whether the call failed — as a
// result marked isError, or as a protocol error for a tool that is not there.
func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return err.Error(), true
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String(), res.IsError
}

func listTools(t *testing.T, cs *mcp.ClientSession) map[string]*mcp.Tool {
	t.Helper()
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string]*mcp.Tool, len(res.Tools))
	for _, tool := range res.Tools {
		out[tool.Name] = tool
	}
	return out
}

func toolNames(tools map[string]*mcp.Tool) []string {
	names := make([]string, 0, len(tools))
	for n := range tools {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// The agent is offered the rail: one search per tool, under the tool's id, and
// nothing that writes.
func TestMCPListsOneSearchPerRailTool(t *testing.T) {
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {})
	tools := listTools(t, mcpSession(t, mcpCfg(f.URL)))

	want := []string{
		"field_names", "field_values", "log_facets", "log_hits",
		"search_api-logs", "search_everything", "search_yeti-logs",
	}
	if got := toolNames(tools); !slices.Equal(got, want) {
		t.Fatalf("tools = %v, want %v", got, want)
	}
	for name, tool := range tools {
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("%s is not marked read-only", name)
		}
	}
	if got := tools["search_api-logs"].Annotations.Title; got != "API Logs" {
		t.Errorf("title = %q, want the tooltip", got)
	}
}

// The boundary the rail is: a search carries its tool's filter as
// extra_filters, and the agent's query arrives beside it, not merged into it.
func TestMCPSearchSendsTheToolFilterAsExtraFilters(t *testing.T) {
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"_time":"2026-01-02T03:04:05Z","_msg":"boom","host":"a"}` + "\n"))
	})
	cs := mcpSession(t, mcpCfg(f.URL))

	text, failed := callTool(t, cs, "search_api-logs", map[string]any{"query": "error"})
	if failed {
		t.Fatalf("search failed: %s", text)
	}
	if got := f.lastForm["extra_filters"]; len(got) != 1 || got[0] != "system:api" {
		t.Errorf("extra_filters = %v, want [system:api]", got)
	}
	if got := f.lastForm.Get("query"); got != "error" {
		t.Errorf("query = %q, want it passed through untouched", got)
	}
	if f.lastForm.Get("start") == "" || f.lastForm.Get("end") == "" {
		t.Errorf("the query was sent unbounded in time: %v", f.lastForm)
	}

	var out struct {
		Count int                 `json:"count"`
		Start string              `json:"start"`
		Rows  []map[string]string `json:"rows"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("answer is not JSON: %v: %s", err, text)
	}
	if out.Count != 1 || len(out.Rows) != 1 || out.Rows[0]["_msg"] != "boom" || out.Start == "" {
		t.Errorf("answer = %s", text)
	}
}

// An empty query means "everything this tool covers", which LogsQL spells *.
func TestMCPSearchWithNoQueryAsksForEverythingInTheTool(t *testing.T) {
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {})
	cs := mcpSession(t, mcpCfg(f.URL))

	if text, failed := callTool(t, cs, "search_yeti-logs", nil); failed {
		t.Fatalf("search failed: %s", text)
	}
	if got := f.lastForm.Get("query"); got != "*" {
		t.Errorf("query = %q, want *", got)
	}
	if got := f.lastForm["extra_filters"]; len(got) != 1 || got[0] != "named_tags.system:yeti" {
		t.Errorf("extra_filters = %v", got)
	}
}

// A tool with allowed_groups does not exist for anyone outside them: not in the
// list, not callable by name, and not reachable through the shared tools.
func TestMCPRestrictedToolIsHiddenAndRefused(t *testing.T) {
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {})
	cfg := mcpCfg(f.URL)
	cfg.Auth.Enabled = true
	cfg.Tools[1].AllowedGroups = []string{"api-team"}

	outsider := mcpSession(t, cfg, "noc")
	tools := listTools(t, outsider)
	if _, ok := tools["search_api-logs"]; ok {
		t.Fatalf("an outsider is offered the restricted tool: %v", toolNames(tools))
	}
	if enum := toolEnum(t, tools["log_hits"]); slices.Contains(enum, "api-logs") {
		t.Errorf("log_hits offers the restricted tool to an outsider: %v", enum)
	}

	for name, args := range map[string]map[string]any{
		"search_api-logs": nil,
		"log_hits":        {"tool": "api-logs"},
		"field_values":    {"tool": "api-logs", "field": "host"},
	} {
		f.lastPath = ""
		if text, failed := callTool(t, outsider, name, args); !failed {
			t.Errorf("%s answered an outsider: %s", name, text)
		}
		if f.lastPath != "" {
			t.Errorf("%s reached VictoriaLogs (%s) for an outsider", name, f.lastPath)
		}
	}

	member := mcpSession(t, cfg, "api-team")
	if _, ok := listTools(t, member)["search_api-logs"]; !ok {
		t.Fatal("a member is not offered the tool")
	}
	if text, failed := callTool(t, member, "search_api-logs", nil); failed {
		t.Fatalf("a member was refused: %s", text)
	}
	if got := f.lastForm["extra_filters"]; len(got) != 1 || got[0] != "system:api" {
		t.Errorf("extra_filters = %v", got)
	}
}

func toolEnum(t *testing.T, tool *mcp.Tool) []string {
	t.Helper()
	b, err := json.Marshal(tool.InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	var sc struct {
		Properties map[string]struct {
			Enum []string `json:"enum"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(b, &sc); err != nil {
		t.Fatal(err)
	}
	return sc.Properties["tool"].Enum
}

// Leaving `tool` out of a shared tool must never mean "no filter": it is the
// first tool the caller may use.
func TestMCPSharedToolsDefaultToTheFirstPermittedTool(t *testing.T) {
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"hits":[],"facets":[],"values":[]}`))
	})
	cfg := mcpCfg(f.URL)
	cfg.Auth.Enabled = true
	cfg.Tools[0].AllowedGroups = []string{"yeti-team"}

	cs := mcpSession(t, cfg, "noc")
	for name, args := range map[string]map[string]any{
		"log_hits":     nil,
		"log_facets":   nil,
		"field_names":  nil,
		"field_values": {"field": "host"},
	} {
		f.lastForm = nil
		if text, failed := callTool(t, cs, name, args); failed {
			t.Fatalf("%s failed: %s", name, text)
		}
		if got := f.lastForm["extra_filters"]; len(got) != 1 || got[0] != "system:api" {
			t.Errorf("%s: extra_filters = %v, want the first permitted tool's [system:api]", name, got)
		}
	}

	// And naming one works as it does in the HTTP API.
	if text, failed := callTool(t, cs, "log_hits", map[string]any{"tool": "everything", "query": "x"}); failed {
		t.Fatalf("log_hits failed: %s", text)
	}
	if got := f.lastForm["extra_filters"]; len(got) != 0 {
		t.Errorf("extra_filters = %v, want none for a tool with no query", got)
	}
}

// A user in none of the groups is offered nothing, and told why.
func TestMCPUserWithNoToolsGetsNoTools(t *testing.T) {
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {})
	cfg := mcpCfg(f.URL)
	cfg.Auth.Enabled = true
	for i := range cfg.Tools {
		cfg.Tools[i].Query = "x:y"
		cfg.Tools[i].AllowedGroups = []string{"staff"}
	}

	cs := mcpSession(t, cfg, "guests")
	if tools := listTools(t, cs); len(tools) != 0 {
		t.Errorf("tools = %v, want none", toolNames(tools))
	}
	if got := cs.InitializeResult().Instructions; !strings.Contains(got, "nothing to read") {
		t.Errorf("instructions do not say why: %q", got)
	}
}

// A config with no rail tools is not an opt-in to publish every log: the
// agent is offered nothing, and the UI no way to connect one.
func TestMCPWithoutRailToolsOffersNothing(t *testing.T) {
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {})
	cfg := config.Default()
	cfg.VictoriaLogs.URL = f.URL

	cs := mcpSession(t, cfg)
	if tools := listTools(t, cs); len(tools) != 0 {
		t.Errorf("tools = %v, want none", toolNames(tools))
	}
	if text, failed := callTool(t, cs, "search_logs", map[string]any{"query": "*"}); !failed {
		t.Errorf("search_logs answered: %s", text)
	}
	if f.lastPath != "" {
		t.Errorf("VictoriaLogs was asked %s", f.lastPath)
	}
}

// What the deployment configured for people to read — column labels, and what
// coded values mean — is what the agent is told too.
func TestMCPSearchDescriptionExplainsFieldsAndValues(t *testing.T) {
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {})
	cfg := mcpCfg(f.URL)
	cfg.ValueStyles = map[string]config.ValueStyle{
		"pop": {Rules: []config.StyleRule{
			{Value: config.StringList{"1"}, Text: "Frankfurt"},
			{Value: config.StringList{"2"}, Text: "Kyiv", Description: "primary"},
			{Default: true, Color: "muted"},
		}},
	}
	cfg.Tools[1].Fields = []config.Field{
		{Name: "pop_id", Label: "PoP", Style: "pop"},
		{Name: "host"},
	}

	got := listTools(t, mcpSession(t, cfg))["search_api-logs"].Description
	for _, want := range []string{`"API Logs"`, "system:api", "pop_id (PoP)", "host", "1 = Frankfurt", "2 = Kyiv — primary",
		// The columns are a selection, not the schema.
		"the entries carry more"} {
		if !strings.Contains(got, want) {
			t.Errorf("description lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "anything else") {
		t.Errorf("a rule that only colours was described:\n%s", got)
	}
}

// The row cap protects the agent's context, so it cannot depend on the far end
// honouring the limit — and it is clamped whatever is asked for.
func TestMCPSearchLimits(t *testing.T) {
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {
		for i := range 1000 {
			_, _ = w.Write([]byte(`{"_msg":"line ` + strconv.Itoa(i) + `"}` + "\n"))
		}
	})
	cs := mcpSession(t, mcpCfg(f.URL))

	count := func(args map[string]any) (int, string) {
		text, failed := callTool(t, cs, "search_everything", args)
		if failed {
			t.Fatalf("search failed: %s", text)
		}
		var out struct {
			Count int `json:"count"`
		}
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatal(err)
		}
		return out.Count, f.lastForm.Get("limit")
	}

	if n, sent := count(map[string]any{"query": "*"}); n != 50 || sent != "50" {
		t.Errorf("default: %d rows, limit=%s sent; want 50", n, sent)
	}
	if n, sent := count(map[string]any{"query": "*", "limit": 7}); n != 7 || sent != "7" {
		t.Errorf("limit 7: %d rows, limit=%s sent", n, sent)
	}
	if n, sent := count(map[string]any{"query": "*", "limit": 100000}); n != 500 || sent != "500" {
		t.Errorf("limit 100000: %d rows, limit=%s sent; want 500", n, sent)
	}
}

func TestMCPSearchReturnsOnlyTheFieldsAskedFor(t *testing.T) {
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"_time":"t","_msg":"boom","host":"a","trace":"long"}` + "\n"))
	})
	cs := mcpSession(t, mcpCfg(f.URL))

	text, failed := callTool(t, cs, "search_everything", map[string]any{"query": "*", "fields": []string{"_msg", "host", "absent"}})
	if failed {
		t.Fatalf("search failed: %s", text)
	}
	var out struct {
		Rows []map[string]string `json:"rows"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Rows) != 1 || len(out.Rows[0]) != 2 || out.Rows[0]["_msg"] != "boom" || out.Rows[0]["host"] != "a" {
		t.Errorf("rows = %v", out.Rows)
	}
}

// Past the size cap the answer stops and says so, rather than filling the
// agent's context with rows it did not need.
func TestMCPSearchTruncatesBySize(t *testing.T) {
	big := strings.Repeat("x", 100<<10)
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {
		for range 10 {
			_, _ = w.Write([]byte(`{"_msg":"` + big + `"}` + "\n"))
		}
	})
	cs := mcpSession(t, mcpCfg(f.URL))

	text, failed := callTool(t, cs, "search_everything", map[string]any{"query": "*"})
	if failed {
		t.Fatalf("search failed: %s", text[:200])
	}
	var out struct {
		Count     int  `json:"count"`
		Truncated bool `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	if !out.Truncated || out.Count != 2 {
		t.Errorf("count = %d, truncated = %v; want 2 rows of 100 KiB and truncated", out.Count, out.Truncated)
	}
}

// One entry bigger than the whole allowance is named, not silently dropped.
func TestMCPSearchSaysWhenOneEntryIsTooLarge(t *testing.T) {
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"_time":"2026-01-02T03:04:05Z","_msg":"` + strings.Repeat("x", 300<<10) + `"}` + "\n"))
	})
	cs := mcpSession(t, mcpCfg(f.URL))

	text, failed := callTool(t, cs, "search_everything", map[string]any{"query": "*"})
	if failed {
		t.Fatalf("search failed: %s", text)
	}
	if len(text) > 4<<10 || !strings.Contains(text, "_vlui_omitted") || !strings.Contains(text, "2026-01-02T03:04:05Z") {
		t.Errorf("answer (%d bytes) = %.300s", len(text), text)
	}
}

// A LogsQL error is the most common failure, and VictoriaLogs names the
// offending token: the agent must see that text to fix its query.
func TestMCPPassesAQueryErrorThrough(t *testing.T) {
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `cannot parse query: unexpected token "|"`, http.StatusBadRequest)
	})
	cs := mcpSession(t, mcpCfg(f.URL))

	for _, name := range []string{"search_everything", "log_hits"} {
		text, failed := callTool(t, cs, name, map[string]any{"query": "| |"})
		if !failed || !strings.Contains(text, `unexpected token "|"`) {
			t.Errorf("%s: failed = %v, text = %q", name, failed, text)
		}
	}
}

// What a transport failure says is this deployment's internal address.
func TestMCPDoesNotLeakTheUpstreamAddress(t *testing.T) {
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {})
	cfg := mcpCfg(f.URL)
	f.Close()

	text, failed := callTool(t, mcpSession(t, cfg), "search_everything", map[string]any{"query": "*"})
	if !failed {
		t.Fatalf("search succeeded against a closed upstream: %s", text)
	}
	if strings.Contains(text, strings.TrimPrefix(f.URL, "http://")) {
		t.Errorf("the error names the upstream: %q", text)
	}
}

// An agent does not reliably know the time, so a range can be given relative
// to now — and a bad one is explained rather than guessed at.
func TestMCPTimeArguments(t *testing.T) {
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {})
	cs := mcpSession(t, mcpCfg(f.URL))

	text, failed := callTool(t, cs, "search_everything", map[string]any{"query": "*", "start": "-15m"})
	if failed {
		t.Fatalf("search failed: %s", text)
	}
	var out struct {
		Start, End string
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	if out.Start == "" || out.End == "" || out.Start >= out.End {
		t.Errorf("range = %s .. %s", out.Start, out.End)
	}

	text, failed = callTool(t, cs, "search_everything", map[string]any{"query": "*", "start": "yesterday"})
	if !failed || !strings.Contains(text, "start") {
		t.Errorf("failed = %v, text = %q", failed, text)
	}
	text, failed = callTool(t, cs, "search_everything", map[string]any{"query": "*", "start": "-1h", "end": "-2h"})
	if !failed || !strings.Contains(text, "before") {
		t.Errorf("failed = %v, text = %q", failed, text)
	}
}

func TestMCPFieldValuesNeedsAField(t *testing.T) {
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {})
	cs := mcpSession(t, mcpCfg(f.URL))

	if text, failed := callTool(t, cs, "field_values", map[string]any{"field": " "}); !failed {
		t.Errorf("answered without a field: %s", text)
	}
}

// A page on another site must not be able to drive the endpoint from a
// browser. Agents send no Origin and are unaffected.
func TestMCPRefusesCrossOriginBrowserRequests(t *testing.T) {
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {})
	srv := httptest.NewServer(mcpHandler(t, mcpCfg(f.URL)))
	t.Cleanup(srv.Close)

	req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("Origin", "https://evil.example")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("status = %d, want 403", res.StatusCode)
	}
}

// The UI shows how to connect an agent, from what the config says — and says
// nothing when the endpoint is off.
func TestConfigTellsTheUIHowToConnectAnAgent(t *testing.T) {
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {})

	mcpOf := func(cfg config.Config) map[string]any {
		rec := httptest.NewRecorder()
		toolServer(t, cfg, &auth.User{Subject: "u1"}).ServeHTTP(rec, get("/config", nil))
		var out struct {
			MCP map[string]any `json:"mcp"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.MCP
	}

	cfg := mcpCfg(f.URL)
	if got := mcpOf(cfg); got != nil {
		t.Errorf("mcp = %v with the endpoint off", got)
	}

	cfg.Auth.Enabled = true
	cfg.Auth.Issuer = "https://idp.example/"
	cfg.Auth.MCP = auth.MCPConfig{
		Enabled: true, ResourceURL: "https://logs.example/logs/mcp",
		ClientIDs: []string{"vlui-mcp", "other"}, CallbackPort: 33418, ServerName: "vlui-prod",
	}
	got := mcpOf(cfg)
	want := map[string]any{
		"server_name": "vlui-prod", "url": "https://logs.example/logs/mcp", "client_id": "vlui-mcp",
		"callback_port":            float64(33418),
		"auth_server_metadata_url": "https://idp.example/.well-known/openid-configuration",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("mcp.%s = %v, want %v", k, got[k], v)
		}
	}

	// An http issuer (a local Keycloak): Claude Code refuses an http
	// authServerMetadataUrl and drops the server, so none is given.
	cfg.Auth.Issuer = "http://localhost:8080/realms/ops"
	if got := mcpOf(cfg); got == nil || got["auth_server_metadata_url"] != nil {
		t.Errorf("mcp = %v, want no auth_server_metadata_url for an http issuer", got)
	}

	// No tool offered to agents: nothing to connect to, so no menu item.
	for i := range cfg.Tools {
		cfg.Tools[i].MCPAllowed = false
	}
	if got := mcpOf(cfg); got != nil {
		t.Errorf("mcp = %v with no tool offered to agents", got)
	}
}

type headerTransport struct{ groups string }

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Test-Groups", h.groups)
	return http.DefaultTransport.RoundTrip(r)
}

// One process serves every user, so the tool list has to follow the caller of
// each request — not whoever happened to connect first.
func TestMCPToolListFollowsTheCallerOnOneEndpoint(t *testing.T) {
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {})
	cfg := mcpCfg(f.URL)
	cfg.Auth.Enabled = true
	cfg.Tools[1].AllowedGroups = []string{"api-team"}

	client := vl.New(vl.Options{URL: cfg.VictoriaLogs.URL, Timeout: cfg.VictoriaLogs.Timeout}, nil)
	h := api.New(cfg, client, nil, nil, slog.New(slog.DiscardHandler), "test", "").MCPHandler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := auth.User{Subject: "u", Groups: strings.Fields(r.Header.Get("X-Test-Groups"))}
		h.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
	}))
	t.Cleanup(srv.Close)

	connect := func(groups string) *mcp.ClientSession {
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(context.Background(),
			&mcp.StreamableClientTransport{
				Endpoint:             srv.URL,
				DisableStandaloneSSE: true,
				HTTPClient:           &http.Client{Transport: headerTransport{groups}},
			}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cs.Close() })
		return cs
	}

	member, outsider := connect("api-team"), connect("noc")
	for range 2 { // interleaved, so a server remembered from the last request would show
		if _, ok := listTools(t, member)["search_api-logs"]; !ok {
			t.Fatal("the member lost the restricted tool")
		}
		if _, ok := listTools(t, outsider)["search_api-logs"]; ok {
			t.Fatal("the outsider was offered the restricted tool")
		}
	}
	if text, failed := callTool(t, outsider, "search_api-logs", nil); !failed {
		t.Errorf("the outsider called the restricted tool: %s", text)
	}
	if text, failed := callTool(t, member, "search_api-logs", nil); failed {
		t.Errorf("the member was refused: %s", text)
	}
}

// mcp_allowed is off by default: switching the endpoint on publishes only the
// tools that say so, and the others cannot be reached by name or through the
// shared tools — including as the default, which in the HTTP API is the first
// tool whatever it is.
func TestMCPOffersOnlyToolsWithMCPAllowed(t *testing.T) {
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"hits":[],"facets":[],"values":[]}`))
	})
	cfg := toolCfg(f.URL) // none opted in
	cfg.Tools[1].MCPAllowed = true

	cs := mcpSession(t, cfg)
	want := []string{"field_names", "field_values", "log_facets", "log_hits", "search_api-logs"}
	tools := listTools(t, cs)
	if got := toolNames(tools); !slices.Equal(got, want) {
		t.Fatalf("tools = %v, want %v", got, want)
	}
	if enum := toolEnum(t, tools["log_hits"]); !slices.Equal(enum, []string{"api-logs"}) {
		t.Errorf("log_hits tool enum = %v, want [api-logs]", enum)
	}

	for name, args := range map[string]map[string]any{
		"search_yeti-logs": nil,
		"log_hits":         {"tool": "yeti-logs"},
		"field_values":     {"tool": "everything", "field": "host"},
	} {
		f.lastPath = ""
		if text, failed := callTool(t, cs, name, args); !failed {
			t.Errorf("%s answered for a tool without mcp_allowed: %s", name, text)
		}
		if f.lastPath != "" {
			t.Errorf("%s reached VictoriaLogs for a tool without mcp_allowed", name)
		}
	}

	// The default is the first tool offered to agents, not the rail's first.
	if text, failed := callTool(t, cs, "log_facets", nil); failed {
		t.Fatalf("log_facets failed: %s", text)
	}
	if got := f.lastForm["extra_filters"]; len(got) != 1 || got[0] != "system:api" {
		t.Errorf("extra_filters = %v, want [system:api]", got)
	}
}

// A rail with no tool opted in offers an agent nothing, and says why.
func TestMCPWithNoToolAllowedOffersNothing(t *testing.T) {
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {})
	cs := mcpSession(t, toolCfg(f.URL))

	if tools := listTools(t, cs); len(tools) != 0 {
		t.Errorf("tools = %v, want none", toolNames(tools))
	}
	if got := cs.InitializeResult().Instructions; !strings.Contains(got, "mcp_allowed") {
		t.Errorf("instructions do not say why: %q", got)
	}
}

// An agent that gives up on a call must not leave its query running at the far
// end until victorialogs.timeout: the SDK does not cancel a stateless call when
// the client goes away, so vlui does.
func TestMCPAbandonedCallCancelsTheUpstreamQuery(t *testing.T) {
	released := make(chan time.Duration, 1)
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
		released <- time.Since(started)
	})
	cfg := mcpCfg(f.URL)
	cfg.VictoriaLogs.Timeout = 10 * time.Second
	cs := mcpSession(t, cfg)

	for _, name := range []string{"search_everything", "log_hits"} {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		_, _ = cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: map[string]any{"query": "*"}})
		cancel()
		select {
		case held := <-released:
			if held > 3*time.Second {
				t.Errorf("%s: the upstream query was held %s after the agent left", name, held)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: the upstream query was still running 5s after the agent left", name)
		}
	}
}

// Per-second buckets over a week would be 600,000 of them: the step is widened
// to at most mcpMaxBuckets, in whole milliseconds, and the answer says so.
func TestMCPHitsStepIsBounded(t *testing.T) {
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"hits":[]}`))
	})
	cs := mcpSession(t, mcpCfg(f.URL))

	cases := []struct {
		args       map[string]any
		step, note string
	}{
		{map[string]any{"start": "-168h", "step": "1s"}, "900000ms", "widened"}, // 604.8s → the next readable width
		{map[string]any{"start": "-1h", "step": "500us"}, "5000ms", "widened"},
		{map[string]any{"start": "-10m", "step": "1ms"}, "600ms", "widened"},
		// Rounded up, so the bound holds: 1.49ms would be 1490 buckets at 1ms.
		{map[string]any{"start": "-1490ms", "step": "1ms"}, "2ms", "widened"},
		{map[string]any{"start": "-1s", "step": "500us"}, "1ms", "widened"},
		{map[string]any{"start": "-1h", "step": "5m"}, "300000ms", ""},
	}
	for _, c := range cases {
		text, failed := callTool(t, cs, "log_hits", c.args)
		if failed {
			t.Fatalf("%v: %s", c.args, text)
		}
		if got := f.lastForm.Get("step"); got != c.step {
			t.Errorf("%v: step sent = %s, want %s", c.args, got, c.step)
		}
		if strings.Contains(text, "widened") != (c.note != "") {
			t.Errorf("%v: answer = %s", c.args, text)
		}
	}

	// Past the end of the readable ladder (a week): "everything since 1970"
	// must still come to at most mcpMaxBuckets buckets.
	for _, start := range []string{"0", "1700-01-01T00:00:00Z"} {
		text, failed := callTool(t, cs, "log_hits", map[string]any{"start": start, "step": "1s"})
		if failed {
			t.Fatalf("start %s: %s", start, text)
		}
		step, err := time.ParseDuration(f.lastForm.Get("step"))
		if err != nil {
			t.Fatal(err)
		}
		from, _ := time.Parse(time.RFC3339Nano, f.lastForm.Get("start"))
		to, _ := time.Parse(time.RFC3339Nano, f.lastForm.Get("end"))
		if buckets := to.Sub(from) / step; buckets > 1000 {
			t.Errorf("start %s: step %s gives %d buckets", start, step, buckets)
		}
	}

	// Split by a field, the groups are capped too.
	if text, failed := callTool(t, cs, "log_hits", map[string]any{"field": "trace_id"}); failed {
		t.Fatal(text)
	}
	if got := f.lastForm.Get("fields_limit"); got != "50" {
		t.Errorf("fields_limit = %q, want 50", got)
	}
}

// The size cap is for every answer, not only rows: field_values of _msg would
// otherwise be whole messages, a thousand at a time.
func TestMCPEveryAnswerIsCapped(t *testing.T) {
	long := strings.Repeat("<x>", 1400) // 4 KiB, and HTML-escapable
	var values, facet []string
	for i := range 1000 {
		values = append(values, `{"value":"`+strconv.Itoa(i)+long+`","hits":1}`)
		facet = append(facet, `{"field_value":"`+strconv.Itoa(i)+long+`","hits":1}`)
	}
	var series []string
	for i := range 2000 {
		series = append(series, `{"fields":{"trace_id":"`+strconv.Itoa(i)+`"},"timestamps":["2026-01-01T00:00:00Z","2026-01-01T00:01:00Z","2026-01-01T00:02:00Z"],"values":[1,2,3],"total":6}`)
	}
	f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/facets"):
			_, _ = w.Write([]byte(`{"facets":[{"field_name":"_msg","values":[` + strings.Join(facet, ",") + `]}]}`))
		case strings.HasSuffix(r.URL.Path, "/hits"):
			_, _ = w.Write([]byte(`{"hits":[` + strings.Join(series, ",") + `]}`))
		default:
			_, _ = w.Write([]byte(`{"values":[` + strings.Join(values, ",") + `]}`))
		}
	})
	cs := mcpSession(t, mcpCfg(f.URL))

	for name, args := range map[string]map[string]any{
		"field_values": {"field": "_msg", "limit": 1000},
		"field_names":  {"limit": 1000},
		"log_facets":   {"limit": 100},
		"log_hits":     {"field": "trace_id"},
	} {
		text, failed := callTool(t, cs, name, args)
		if failed {
			t.Fatalf("%s: %.200s", name, text)
		}
		if len(text) > 260<<10 {
			t.Errorf("%s: answer is %d bytes, over the cap", name, len(text))
		}
		if !strings.Contains(text, `"truncated":true`) {
			t.Errorf("%s: a cut answer does not say so", name)
		}
		if strings.Contains(text, `\u003c`) {
			t.Errorf("%s: the answer is HTML-escaped", name)
		}
	}
}

// An entry VictoriaLogs could not finish sending is not one that did not
// match: the answer says rows are missing, or fails if there are none.
func TestMCPSearchReportsAnUnreadableEntry(t *testing.T) {
	cases := []struct {
		name, body string
		failed     bool
		rows       int
	}{
		{"cut off at the end", `{"_msg":"a"}` + "\n" + `{"_msg":"b","host":`, false, 1},
		{"garbage in the middle", `{"_msg":"a"}` + "\n" + "<html>oops</html>\n" + `{"_msg":"c"}` + "\n", false, 1},
		{"only a cut-off entry", `{"_msg":"a","ho`, true, 0},
		{"a whole last entry without its newline", `{"_msg":"a"}` + "\n" + `{"_msg":"b"}`, false, 2},
	}
	for _, c := range cases {
		f := newFakeVL(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(c.body)) })
		text, failed := callTool(t, mcpSession(t, mcpCfg(f.URL)), "search_everything", map[string]any{"query": "*"})
		if failed != c.failed {
			t.Errorf("%s: failed = %v, want %v: %s", c.name, failed, c.failed, text)
			continue
		}
		if failed {
			if !strings.Contains(text, "could not be read") {
				t.Errorf("%s: %q", c.name, text)
			}
			continue
		}
		var out struct {
			Count int    `json:"count"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatal(err)
		}
		wantErr := c.name != "a whole last entry without its newline"
		if out.Count != c.rows || (out.Error != "") != wantErr {
			t.Errorf("%s: count %d, error %q", c.name, out.Count, out.Error)
		}
	}
}
