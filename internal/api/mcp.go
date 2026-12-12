package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/yeti-switch/vlui/internal/config"
	"github.com/yeti-switch/vlui/internal/vl"
)

/* The MCP endpoint: the rail, for an AI agent.
 *
 * Each tool of the rail is registered as an MCP tool of its own — search_<id> —
 * so what the agent is offered is what the signed-in user sees in the UI, under
 * the same names. Around them sit a few tools that take the rail tool as an
 * argument: the histogram, the facets and the field lookups.
 *
 * Nothing here is a second way to read logs. Every call resolves its rail tool
 * through toolFor, exactly as the HTTP API does, so the tool's filter is sent
 * as extra_filters and allowed_groups is checked on each call. The user comes
 * from the context, where auth.BearerMiddleware put it.
 */

// MCPHandler serves the Model Context Protocol over streamable HTTP. The caller
// mounts it behind auth.BearerMiddleware.
func (s *Server) MCPHandler() http.Handler {
	/* The tool list differs per caller: only tools with mcp_allowed exist here
	 * at all, and of those a tool with allowed_groups exists only for those
	 * groups. A server is therefore built per SET of offered tools and kept —
	 * the configuration never changes while the process runs, so there are at
	 * most as many as there are distinct sets among the users, a handful.
	 */
	var servers sync.Map // offered tool ids, joined → *mcp.Server

	h := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		tools := s.mcpTools(r.Context())
		ids := make([]string, len(tools))
		for i, t := range tools {
			ids[i] = t.ID
		}
		key := strings.Join(ids, "\x00")
		if srv, ok := servers.Load(key); ok {
			return srv.(*mcp.Server)
		}
		srv, _ := servers.LoadOrStore(key, s.mcpServer(tools))
		return srv.(*mcp.Server)
	}, &mcp.StreamableHTTPOptions{
		// No session survives a request: nothing to share between replicas, and
		// nothing to lose in a restart.
		Stateless:    true,
		JSONResponse: true,
		Logger:       s.log,
		// The SDK refuses a request that arrives on loopback with a public Host
		// header, which behind a reverse proxy on the same machine is every
		// request. That check is for local servers with no authentication;
		// this endpoint is never served without a bearer token.
		DisableLocalhostProtection: true,
		// A browser on another site has no business here. Agents send no
		// Origin, and are unaffected.
		CrossOriginProtection: http.NewCrossOriginProtection(),
	})

	// The SDK runs a stateless tool call on a context that is NOT cancelled
	// when the client goes away, so an agent that gives up on a call would
	// leave its VictoriaLogs query running until victorialogs.timeout. The
	// request's own context is put where guard finds it, to tie the two.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestCtxKey{}, r.Context())))
	})
}

type requestCtxKey struct{}

/* guard wraps every tool handler:
 *
 *   - It cancels the call when the HTTP request that carries it ends — the
 *     agent hung up, or timed out — which the SDK does not do on its own.
 *
 *   - It turns a panic into a failed call. The SDK runs handlers on its own
 *     goroutine, out of reach of the router's Recoverer, so a panic there would
 *     otherwise take the whole process down with it.
 */
func guard[In any](s *Server, name string, h mcp.ToolHandlerFor[In, any]) mcp.ToolHandlerFor[In, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in In) (res *mcp.CallToolResult, out any, err error) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		if rc, ok := ctx.Value(requestCtxKey{}).(context.Context); ok {
			defer context.AfterFunc(rc, cancel)()
		}
		defer func() {
			if p := recover(); p != nil {
				s.log.Error("mcp: tool panicked", "tool", name, "panic", p, "stack", string(debug.Stack()))
				res, out, err = nil, nil, errors.New("internal error")
			}
		}()
		return h(ctx, req, in)
	}
}

// MCPSearchName is the MCP name of a rail tool's search. Config keeps a tool id
// to what an MCP name may be made of — ASCII letters, digits, "-" and "_" — and,
// with mcp_allowed, short enough.
func MCPSearchName(id string) string { return "search_" + id }

func (s *Server) mcpServer(tools []*config.Tool) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "vlui", Version: s.version},
		// The SDK's own complaints — a tool it could not register, a message it
		// could not read — go to vlui's log rather than nowhere.
		&mcp.ServerOptions{Instructions: s.mcpInstructions(tools), Logger: s.log})

	// Nothing open to this caller's agent — no tool has mcp_allowed, those that
	// do are restricted to other groups, or there is no rail at all: there is
	// nothing it may read, and tools that could only refuse would say so less
	// clearly than the instructions do. A config with no tools is no exception:
	// it is not an opt-in to publish every log.
	if len(tools) == 0 {
		return srv
	}

	ro := func(title string) *mcp.ToolAnnotations {
		return &mcp.ToolAnnotations{ReadOnlyHint: true, Title: title}
	}

	for _, t := range tools {
		name, id := MCPSearchName(t.ID), t.ID
		mcp.AddTool(srv, &mcp.Tool{
			Name:        name,
			Description: s.searchDescription(t),
			Annotations: ro(t.Tooltip),
		}, guard(s, name, func(ctx context.Context, _ *mcp.CallToolRequest, in searchIn) (*mcp.CallToolResult, any, error) {
			return s.mcpSearch(ctx, name, id, in)
		}))
	}

	mcp.AddTool(srv, &mcp.Tool{
		Name: "log_hits",
		Description: "Count matching log entries over time, in buckets of `step`: the histogram above the UI's table. " +
			"Cheap, so use it to see where the entries are before fetching them. `field` splits the counts by that field's values.",
		InputSchema: s.sharedSchema(schemaOf[hitsIn](), tools),
		Annotations: ro("Hits over time"),
	}, guard(s, "log_hits", s.mcpHits))

	mcp.AddTool(srv, &mcp.Tool{
		Name: "log_facets",
		Description: "The most frequent values of every field across the matching log entries, with their counts. " +
			"The quickest way to learn what fields a slice of the logs has and what is in them.",
		InputSchema: s.sharedSchema(schemaOf[facetsIn](), tools),
		Annotations: ro("Field facets"),
	}, guard(s, "log_facets", s.mcpFacets))

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "field_names",
		Description: "List the field names present in the matching log entries, with how many entries carry each.",
		InputSchema: s.sharedSchema(schemaOf[fieldNamesIn](), tools),
		Annotations: ro("Field names"),
	}, guard(s, "field_names", s.mcpFieldNames))

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "field_values",
		Description: "List the values one field takes in the matching log entries, most frequent first.",
		InputSchema: s.sharedSchema(schemaOf[fieldValuesIn](), tools),
		Annotations: ro("Field values"),
	}, guard(s, "field_values", s.mcpFieldValues))

	return srv
}

const searchHelp = " Returns {start, end, limit, count, rows}: rows are the entries as logged. " +
	"`truncated` is set when the answer was cut short for size — narrow the query or the time range, or name the `fields` you need."

func (s *Server) mcpInstructions(tools []*config.Tool) string {
	var b strings.Builder
	b.WriteString("vlui reads logs from VictoriaLogs on behalf of the signed-in user. Everything here is read-only.\n\n")

	if len(tools) == 0 {
		b.WriteString("No log tool here is offered to AI agents for this user — none has mcp_allowed in vlui's config, " +
			"or those that do are restricted to groups the user is not in — so there is nothing to read. " +
			"Tell them to ask whoever runs this vlui for access.\n")
		return b.String()
	}
	b.WriteString("Each search_* tool is one icon of the UI's left rail: a named slice of the logs, " +
		"restricted on the server to that slice whatever the query says. Pick the one whose description fits the question.")
	b.WriteString(" log_hits, log_facets, field_names and field_values look at one such slice too: pass its id as `tool`.")
	b.WriteString("\n\nBefore fetching entries from a wide time range, use log_hits to see how many there are and when, " +
		"and log_facets or field_names to learn which fields exist. " +
		"Time arguments take RFC3339, unix milliseconds, or a duration back from now such as -15m or -6h; " +
		"every answer says which range it covered. " +
		fmt.Sprintf("With no start, a query covers the last %s.\n\n", s.cfg.VictoriaLogs.DefaultRange))

	b.WriteString("Queries are LogsQL (https://docs.victoriametrics.com/victorialogs/logsql/): " +
		"a bare word or \"a phrase\" matches the message; field:value matches a word in a field, field:=\"exact value\" the whole value, " +
		"field:~\"regexp\" a pattern; combine with AND, OR, NOT and parentheses; " +
		"pipes transform the result, e.g. `error | stats by (host) count() hits` or `| fields _time, _msg`.")

	if len(s.cfg.Queries) > 0 {
		b.WriteString("\n\nQueries this deployment keeps at hand:\n")
		for i, q := range s.cfg.Queries {
			if i == maxListed {
				break
			}
			fmt.Fprintf(&b, "- %s: %s\n", q.Name, clip(q.Query, 300))
		}
	}
	return b.String()
}

// What a generated description may hold. A description is read by the agent on
// every turn, so a deployment with a long lookup table must not be able to turn
// it into the bulk of the conversation.
const (
	maxListed      = 20   // fields per tool, rules per style, preset queries
	maxDescription = 4000 // bytes
)

// searchDescription says what a rail tool's logs are, in the terms the
// deployment configured for people: its tooltip, its columns and their labels,
// and what coded values mean.
func (s *Server) searchDescription(t *config.Tool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Search the %q logs, newest first", t.Tooltip)
	if t.Query != "" {
		fmt.Fprintf(&b, ": the entries matching `%s`, a filter the server always applies. The query narrows within them; empty returns them all", t.Query)
	}
	b.WriteString(".")
	b.WriteString(searchHelp)
	if len(t.Fields) == 0 {
		b.WriteString(" field_names or log_facets, with tool " + t.ID + ", list the fields its entries have.")
	}

	if len(t.Fields) > 0 {
		b.WriteString("\nFields the UI shows as columns (the entries carry more; field_names or log_facets list them all):")
		for i, f := range t.Fields {
			if i == maxListed {
				b.WriteString(" …")
				break
			}
			b.WriteString(" " + f.Name)
			if f.Label != "" {
				fmt.Fprintf(&b, " (%s)", f.Label)
			}
			if i < len(t.Fields)-1 {
				b.WriteString(",")
			}
		}
	}

	// What the UI shows in place of a logged value, or says about it in the
	// tooltip. Rows carry the logged values, since those are what a query
	// filters on; this is the key to reading them.
	seen := map[string]bool{}
	for _, f := range t.Fields {
		if f.Style == "" || seen[f.Name] {
			continue
		}
		seen[f.Name] = true
		if m := ruleMeanings(s.cfg.ValueStyles[f.Style].Rules); m != "" {
			fmt.Fprintf(&b, "\nValues of %s: %s", f.Name, m)
		}
	}
	return clip(b.String(), maxDescription)
}

// ruleMeanings renders the rules of a style that say what a value means:
// "1 = Frankfurt; 400-499 = client error". Rules that only colour are skipped.
func ruleMeanings(rules []config.StyleRule) string {
	var parts []string
	for _, r := range rules {
		meaning := r.Text
		if r.Description != "" {
			if meaning != "" {
				meaning += " — "
			}
			meaning += r.Description
		}
		if meaning == "" {
			continue
		}
		if len(parts) == maxListed {
			parts = append(parts, "…")
			break
		}
		var match string
		switch {
		case len(r.Value) > 0:
			match = strings.Join(r.Value, ", ")
		case r.Range != "":
			match = r.Range
		case r.Prefix != "":
			match = r.Prefix + "*"
		default:
			match = "anything else"
		}
		parts = append(parts, match+" = "+meaning)
	}
	return strings.Join(parts, "; ")
}

func clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	// Back to a rune boundary, so the cut is not half a character.
	cut := max
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut] + "…"
}

func schemaOf[T any]() *jsonschema.Schema {
	sc, err := jsonschema.For[T](nil)
	if err != nil {
		// The types are this file's own; a schema that cannot be built is a
		// programming error, found by the first test that starts the server.
		panic(fmt.Sprintf("mcp: input schema: %v", err))
	}
	return sc
}

// sharedSchema fits the `tool` argument to the caller: the ids they may name.
func (s *Server) sharedSchema(sc *jsonschema.Schema, tools []*config.Tool) *jsonschema.Schema {
	p := sc.Properties["tool"]
	if p == nil {
		return sc
	}
	names := make([]string, len(tools))
	for i, t := range tools {
		p.Enum = append(p.Enum, t.ID)
		names[i] = fmt.Sprintf("%s (%s)", t.ID, t.Tooltip)
	}
	p.Description = "which slice of the logs to look at: " + clip(strings.Join(names, ", "), 1000) +
		". Default " + tools[0].ID + "."
	return sc
}

type searchIn struct {
	Query  string   `json:"query,omitempty" jsonschema:"LogsQL query. Empty returns everything the tool covers."`
	Start  string   `json:"start,omitempty" jsonschema:"start of the time range: RFC3339, unix milliseconds, or a duration back from now such as -1h. Default: the server's default range before end."`
	End    string   `json:"end,omitempty" jsonschema:"end of the time range, in the same forms. Default: now."`
	Limit  int      `json:"limit,omitempty" jsonschema:"how many of the most recent matching entries to return. Default 50, at most 500."`
	Fields []string `json:"fields,omitempty" jsonschema:"return only these fields of each entry, e.g. _time and _msg. Default: all of them."`
}

type hitsIn struct {
	Tool  string `json:"tool,omitempty"`
	Query string `json:"query,omitempty" jsonschema:"LogsQL query. Empty counts everything the tool covers."`
	Start string `json:"start,omitempty" jsonschema:"start of the time range: RFC3339, unix milliseconds, or a duration back from now such as -1h"`
	End   string `json:"end,omitempty" jsonschema:"end of the time range, in the same forms. Default: now."`
	Step  string `json:"step,omitempty" jsonschema:"bucket width as a duration, e.g. 5m or 1h. Default: about 120 buckets across the range."`
	Field string `json:"field,omitempty" jsonschema:"split the counts by the values of this field"`
}

type facetsIn struct {
	Tool  string `json:"tool,omitempty"`
	Query string `json:"query,omitempty" jsonschema:"LogsQL query. Empty looks at everything the tool covers."`
	Start string `json:"start,omitempty" jsonschema:"start of the time range: RFC3339, unix milliseconds, or a duration back from now such as -1h"`
	End   string `json:"end,omitempty" jsonschema:"end of the time range, in the same forms. Default: now."`
	Limit int    `json:"limit,omitempty" jsonschema:"values to return per field. Default 10, at most 100."`
}

type fieldNamesIn struct {
	Tool   string `json:"tool,omitempty"`
	Query  string `json:"query,omitempty" jsonschema:"LogsQL query. Empty looks at everything the tool covers."`
	Start  string `json:"start,omitempty" jsonschema:"start of the time range: RFC3339, unix milliseconds, or a duration back from now such as -1h"`
	End    string `json:"end,omitempty" jsonschema:"end of the time range, in the same forms. Default: now."`
	Filter string `json:"filter,omitempty" jsonschema:"only names containing this text"`
	Limit  int    `json:"limit,omitempty" jsonschema:"names to return. Default 200, at most 1000."`
}

type fieldValuesIn struct {
	Tool   string `json:"tool,omitempty"`
	Field  string `json:"field" jsonschema:"the field whose values to list"`
	Query  string `json:"query,omitempty" jsonschema:"LogsQL query. Empty looks at everything the tool covers."`
	Start  string `json:"start,omitempty" jsonschema:"start of the time range: RFC3339, unix milliseconds, or a duration back from now such as -1h"`
	End    string `json:"end,omitempty" jsonschema:"end of the time range, in the same forms. Default: now."`
	Filter string `json:"filter,omitempty" jsonschema:"only values containing this text"`
	Limit  int    `json:"limit,omitempty" jsonschema:"values to return. Default 200, at most 1000."`
}

const (
	mcpDefaultRows = 50
	mcpMaxRows     = 500

	// mcpMaxBytes caps the rows of one answer. An agent reads every byte it is
	// sent, on every later turn too: past this, more rows are worth less than a
	// narrower question.
	mcpMaxBytes = 256 << 10

	mcpMaxFacetValues = 100
	mcpMaxValues      = 1000

	// mcpMaxValueLen clips one field value in the field and facet lists: they
	// are for learning what values look like, and a field like _msg would
	// otherwise put whole messages, thousands at a time, into the answer.
	mcpMaxValueLen = 512

	// mcpMaxBuckets bounds log_hits: per-second buckets over a week would be
	// 600,000 of them, which VictoriaLogs computes zero-filled and the agent
	// cannot read. A step that would make more is widened, and the answer says
	// which step it used.
	mcpMaxBuckets = 1000

	// mcpMaxSeries bounds log_hits split by a field: VictoriaLogs folds the rest
	// into one group.
	mcpMaxSeries = 50
)

// mcpScope is what every tool settles before it asks VictoriaLogs anything:
// which rail tool, which query, which range.
type mcpScope struct {
	tool  *config.Tool
	query string
	rng   vl.Range
}

// scope resolves the rail tool exactly as the HTTP API does, and then refuses
// one the config does not offer to agents. id is empty for the shared tools
// when the caller named none: then it is the first tool their agent may use —
// never "no filter", and never the HTTP API's first tool, which may be one
// without mcp_allowed.
func (s *Server) scope(ctx context.Context, id, query, start, end string) (mcpScope, error) {
	if len(s.cfg.Tools) == 0 {
		// Unreachable — no tools are registered then — and kept that way.
		return mcpScope{}, &toolError{code: http.StatusForbidden, msg: "no log tool is offered to agents"}
	}
	if id == "" {
		avail := s.mcpTools(ctx)
		if len(avail) == 0 {
			return mcpScope{}, &toolError{code: http.StatusForbidden, msg: "no log tool is offered to agents for this user"}
		}
		id = avail[0].ID
	}
	tool, err := s.toolFor(ctx, id)
	if err != nil {
		return mcpScope{}, err
	}
	if tool != nil && !tool.MCPAllowed {
		return mcpScope{}, &toolError{code: http.StatusForbidden,
			msg: fmt.Sprintf("tool %q is not offered to agents (mcp_allowed is off)", tool.ID)}
	}
	// Like the UI's autocomplete and unlike its query box, an empty query is
	// allowed with no tool filter too: every call here is bounded in time and
	// in size, and "what is in these logs" is a fair first question.
	if query = strings.TrimSpace(query); query == "" {
		query = "*"
	}
	rng, err := s.mcpRange(start, end)
	if err != nil {
		return mcpScope{}, inputError(err.Error())
	}
	return mcpScope{tool: tool, query: query, rng: rng}, nil
}

func (s *Server) mcpRange(start, end string) (vl.Range, error) {
	now := time.Now()
	e, err := mcpTime(end, now)
	if err != nil {
		return vl.Range{}, fmt.Errorf("end: %w", err)
	}
	st, err := mcpTime(start, now)
	if err != nil {
		return vl.Range{}, fmt.Errorf("start: %w", err)
	}
	return s.rangeOf(st, e)
}

// mcpTime is parseTime that also reads "-15m": an agent does not reliably know
// what time it is, and "the last quarter of an hour" should not depend on it.
func mcpTime(v string, now time.Time) (time.Time, error) {
	v = strings.TrimSpace(v)
	if strings.HasPrefix(v, "-") {
		if d, err := time.ParseDuration(v[1:]); err == nil {
			return now.Add(-d), nil
		}
	}
	if v == "now" {
		return now, nil
	}
	t, err := parseTime(v)
	if err != nil {
		return time.Time{}, fmt.Errorf("%q is not RFC3339, unix milliseconds, or a duration back from now like -15m", v)
	}
	return t, nil
}

// span is the range an answer covered, so the agent learns what the defaults
// came to and what "now" was.
type span struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

func spanOf(r vl.Range) span { return span{Start: r.Start.UTC(), End: r.End.UTC()} }

func (s *Server) mcpSearch(ctx context.Context, name, id string, in searchIn) (*mcp.CallToolResult, any, error) {
	sc, err := s.scope(ctx, id, in.Query, in.Start, in.End)
	if err != nil {
		return s.mcpFail(name, err)
	}

	limit := in.Limit
	if limit <= 0 {
		limit = mcpDefaultRows
	}
	limit = min(limit, mcpMaxRows, s.cfg.VictoriaLogs.MaxRows)

	ctx, cancel := context.WithTimeout(ctx, s.cfg.VictoriaLogs.Timeout)
	defer cancel()
	defer s.m.QueryStarted()()

	body, err := s.vl.Query(ctx, vl.QueryParams{Query: sc.query, Range: sc.rng, Limit: limit, Filters: filters(sc.tool)})
	if err != nil {
		return s.mcpFail(name, err)
	}
	// Closing the body is what stops the query at the far end.
	defer body.Close()

	out := struct {
		span
		Limit     int               `json:"limit"`
		Count     int               `json:"count"`
		Truncated bool              `json:"truncated,omitempty"`
		Error     string            `json:"error,omitempty"`
		Rows      []json.RawMessage `json:"rows"`
	}{span: spanOf(sc.rng), Limit: limit, Rows: []json.RawMessage{}}

	br := bufio.NewReaderSize(body, 64<<10)
	size := 0
	for len(out.Rows) < limit {
		line, readErr := br.ReadBytes('\n')
		row := projectRow(line, in.Fields)
		if row == nil && len(bytes.TrimSpace(line)) > 0 && (readErr == nil || errors.Is(readErr, io.EOF)) {
			// VictoriaLogs writes nothing but JSON objects, one a line. A line
			// that is not one — or an entry cut off before its newline at the
			// end — is a stream gone wrong, and its entry is lost: say so
			// rather than answer as if it never matched.
			readErr = errBrokenRow
		}
		if row != nil {
			if size+len(row) > mcpMaxBytes {
				out.Truncated = true
				// One entry larger than the whole allowance: say so in its
				// place, or the answer would be empty with no reason given.
				if len(out.Rows) == 0 {
					out.Rows = append(out.Rows, oversizeRow(row))
				}
				break
			}
			size += len(row)
			out.Rows = append(out.Rows, row)
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				if len(out.Rows) == 0 {
					return s.mcpFail(name, readErr)
				}
				// Rows already read are still true; the answer says it is short.
				s.log.Warn("mcp: query stream failed part-way", "tool", name, "rows", len(out.Rows), "err", readErr)
				out.Error = "the stream from VictoriaLogs broke off before the query finished; these rows are incomplete"
				if errors.Is(readErr, errBrokenRow) {
					out.Error = "VictoriaLogs sent an entry that could not be read; the rows after it are missing"
				}
				if errors.Is(readErr, context.DeadlineExceeded) {
					out.Error = "VictoriaLogs did not finish in time; these rows are incomplete — narrow the time range or the query"
				}
			}
			break
		}
	}
	out.Count = len(out.Rows)
	s.m.AddRows(out.Count)
	s.m.AddBytes(int64(size))
	return jsonResult(out)
}

// errBrokenRow is a line of the query stream that is not a whole JSON object.
var errBrokenRow = errors.New("VictoriaLogs sent an entry that could not be read")

// projectRow is one NDJSON line as a row of the answer: whole, or only the
// fields asked for. Nil for a blank line or one that is not a JSON object.
func projectRow(line []byte, fields []string) json.RawMessage {
	line = []byte(strings.TrimSpace(string(line)))
	if len(line) == 0 || line[0] != '{' || !json.Valid(line) {
		return nil
	}
	if len(fields) == 0 {
		return line
	}
	var entry map[string]json.RawMessage
	if err := json.Unmarshal(line, &entry); err != nil {
		return nil
	}
	picked := make(map[string]json.RawMessage, len(fields))
	for _, f := range fields {
		if v, ok := entry[f]; ok {
			picked[f] = v
		}
	}
	b, err := marshal(picked)
	if err != nil {
		return nil
	}
	return b
}

func oversizeRow(row json.RawMessage) json.RawMessage {
	var entry struct {
		Time json.RawMessage `json:"_time,omitempty"`
	}
	_ = json.Unmarshal(row, &entry)
	b, _ := json.Marshal(struct {
		Time    json.RawMessage `json:"_time,omitempty"`
		Omitted string          `json:"_vlui_omitted"`
	}{entry.Time, fmt.Sprintf("this entry is %d bytes, too large to return whole: ask for specific fields", len(row))})
	return b
}

func (s *Server) mcpHits(ctx context.Context, _ *mcp.CallToolRequest, in hitsIn) (*mcp.CallToolResult, any, error) {
	sc, err := s.scope(ctx, in.Tool, in.Query, in.Start, in.End)
	if err != nil {
		return s.mcpFail("log_hits", err)
	}
	window := sc.rng.End.Sub(sc.rng.Start)
	step := niceStep(window, targetBuckets)
	if in.Step != "" {
		d, err := time.ParseDuration(in.Step)
		if err != nil || d <= 0 {
			return s.mcpFail("log_hits", inputError(fmt.Sprintf("step: %q is not a duration like 5m", in.Step)))
		}
		step = d
	}
	step, widened := hitsStep(step, window)

	p := vl.HitsParams{Query: sc.query, Range: sc.rng, Filters: filters(sc.tool), Step: step, Field: in.Field}
	if in.Field != "" {
		p.FieldsLimit = mcpMaxSeries
	}
	out, err := s.vl.Hits(ctx, p)
	if err != nil {
		return s.mcpFail("log_hits", err)
	}
	series, truncated := capItems(out.Hits, mcpMaxBytes)
	if series == nil {
		series = []vl.HitsSeries{}
	}
	note := ""
	if widened {
		note = fmt.Sprintf("step widened to %s: at most %d buckets per answer", step, mcpMaxBuckets)
	}
	return jsonResult(struct {
		span
		StepSeconds float64         `json:"step_seconds"`
		Note        string          `json:"note,omitempty"`
		Truncated   bool            `json:"truncated,omitempty"`
		Hits        []vl.HitsSeries `json:"hits"`
	}{spanOf(sc.rng), step.Seconds(), note, truncated, series})
}

// hitsStep is the bucket width actually used: whole milliseconds, which is what
// VictoriaLogs is sent, and wide enough for at most mcpMaxBuckets buckets.
func hitsStep(step, window time.Duration) (time.Duration, bool) {
	min := minStep(window)
	if step < min {
		// From a second up, the same readable widths the UI's histogram uses:
		// "10m", not the exact "10m4.8s" that a thousand buckets would be. The
		// ladder stops at a week, so a range longer than a thousand weeks —
		// an agent asking for "everything since 1970" — keeps min itself.
		if min >= time.Second {
			return max(niceStep(window, mcpMaxBuckets), min), true
		}
		return min, true
	}
	return step.Truncate(time.Millisecond), false
}

// minStep is the narrowest step that gives at most mcpMaxBuckets buckets over
// window, in whole milliseconds: rounded up, so the bound holds, except for a
// remainder under stepSlack — the microseconds it took to compute "an hour
// ago", which would otherwise turn a 1ms step into 2ms.
func minStep(window time.Duration) time.Duration {
	const stepSlack = 10 * time.Microsecond
	exact := window / mcpMaxBuckets
	min := exact.Truncate(time.Millisecond)
	if exact-min > stepSlack {
		min += time.Millisecond
	}
	return max(min, time.Millisecond)
}

func (s *Server) mcpFacets(ctx context.Context, _ *mcp.CallToolRequest, in facetsIn) (*mcp.CallToolResult, any, error) {
	sc, err := s.scope(ctx, in.Tool, in.Query, in.Start, in.End)
	if err != nil {
		return s.mcpFail("log_facets", err)
	}
	out, err := s.vl.Facets(ctx, vl.FacetsParams{
		Query: sc.query, Range: sc.rng, Filters: filters(sc.tool),
		Limit: bounded(in.Limit, defaultFacetValues, mcpMaxFacetValues),
	})
	if err != nil {
		return s.mcpFail("log_facets", err)
	}
	facets, truncated := capFacets(out.Facets, mcpMaxBytes)
	return jsonResult(struct {
		span
		Truncated bool       `json:"truncated,omitempty"`
		Facets    []vl.Facet `json:"facets"`
	}{spanOf(sc.rng), truncated, facets})
}

func (s *Server) mcpFieldNames(ctx context.Context, _ *mcp.CallToolRequest, in fieldNamesIn) (*mcp.CallToolResult, any, error) {
	return s.mcpValues(ctx, "field_names", in.Tool, in.Query, in.Start, in.End,
		vl.ValuesParams{Filter: in.Filter, Limit: in.Limit}, s.vl.FieldNames)
}

func (s *Server) mcpFieldValues(ctx context.Context, _ *mcp.CallToolRequest, in fieldValuesIn) (*mcp.CallToolResult, any, error) {
	if strings.TrimSpace(in.Field) == "" {
		return s.mcpFail("field_values", inputError(errFieldRequired.Error()))
	}
	return s.mcpValues(ctx, "field_values", in.Tool, in.Query, in.Start, in.End,
		vl.ValuesParams{Field: in.Field, Filter: in.Filter, Limit: in.Limit}, s.vl.FieldValues)
}

func (s *Server) mcpValues(ctx context.Context, name, id, query, start, end string, p vl.ValuesParams,
	call func(context.Context, vl.ValuesParams) (vl.Values, error)) (*mcp.CallToolResult, any, error) {
	sc, err := s.scope(ctx, id, query, start, end)
	if err != nil {
		return s.mcpFail(name, err)
	}
	p.Query, p.Range, p.Filters = sc.query, sc.rng, filters(sc.tool)
	p.Limit = bounded(p.Limit, defaultValueLimit, mcpMaxValues)

	out, err := call(ctx, p)
	if err != nil {
		return s.mcpFail(name, err)
	}
	for i := range out.Values {
		out.Values[i].Value = clip(out.Values[i].Value, mcpMaxValueLen)
	}
	values, truncated := capItems(out.Values, mcpMaxBytes)
	if values == nil {
		values = []vl.Value{}
	}
	return jsonResult(struct {
		span
		Truncated bool       `json:"truncated,omitempty"`
		Values    []vl.Value `json:"values"`
	}{spanOf(sc.rng), truncated, values})
}

// capItems keeps the leading items whose JSON fits in budget bytes, and says
// whether any were left out.
func capItems[T any](items []T, budget int) ([]T, bool) {
	used := 0
	for i, it := range items {
		b, err := marshal(it)
		if err != nil {
			return items[:i], true
		}
		if used += len(b) + 1; used > budget {
			return items[:i], true
		}
	}
	return items, false
}

// capFacets is capItems over every field's values together, with each value
// clipped: one field with long values must not crowd out all the others
// whole, so they are cut where the budget runs out instead.
func capFacets(facets []vl.Facet, budget int) ([]vl.Facet, bool) {
	out := make([]vl.Facet, 0, len(facets))
	used := 0
	for _, f := range facets {
		used += len(f.FieldName) + 32
		vals := make([]vl.FacetValue, 0, len(f.Values))
		for _, v := range f.Values {
			v.FieldValue = clip(v.FieldValue, mcpMaxValueLen)
			b, _ := marshal(v)
			if used += len(b) + 1; used > budget {
				if len(vals) > 0 {
					out = append(out, vl.Facet{FieldName: f.FieldName, Values: vals})
				}
				return out, true
			}
			vals = append(vals, v)
		}
		out = append(out, vl.Facet{FieldName: f.FieldName, Values: vals})
	}
	return out, false
}

func bounded(n, def, max int) int {
	if n <= 0 {
		return def
	}
	return min(n, max)
}

// inputError is something the caller got wrong, shown as it is.
type inputError string

func (e inputError) Error() string { return string(e) }

// mcpFail answers a tool call that could not be served. The SDK turns the
// error into a result marked isError, with its text for the agent to read.
func (s *Server) mcpFail(tool string, err error) (*mcp.CallToolResult, any, error) {
	return nil, nil, errors.New(s.mcpShownFor(tool, err))
}

/* mcpShownFor is what the agent is told about a failure, and it follows the
 * HTTP API's rule (see upstream): what VictoriaLogs said is passed on verbatim,
 * because a LogsQL syntax error names the offending token and the agent can do
 * nothing with "query failed". What is not passed on is a transport failure,
 * whose text is this deployment's internal addresses.
 */
func (s *Server) mcpShownFor(tool string, err error) string {
	var te *toolError
	var ie inputError
	var vlErr *vl.Error
	switch {
	case errors.As(err, &te):
		s.log.Warn("mcp: tool refused", "tool", tool, "err", te.msg)
		return te.msg
	case errors.As(err, &ie):
		return string(ie)
	case errors.Is(err, errBrokenRow):
		s.log.Warn("mcp: victorialogs sent an unreadable entry", "tool", tool)
		return err.Error()
	case errors.Is(err, context.DeadlineExceeded):
		s.log.Warn("mcp: victorialogs timed out", "tool", tool)
		return "VictoriaLogs did not answer in time: narrow the time range or the query"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.As(err, &vlErr):
		if vlErr.StatusCode < 400 || vlErr.StatusCode >= 500 {
			s.log.Warn("mcp: victorialogs error", "tool", tool, "status", vlErr.StatusCode, "err", vlErr.Body)
		}
		return vlErr.Error()
	}
	s.log.Error("mcp: victorialogs unreachable", "tool", tool, "err", err)
	return "VictoriaLogs is unreachable"
}

// jsonResult answers with JSON as text: what an agent reads best, and no output
// schema to keep in step with the client's types.
func jsonResult(v any) (*mcp.CallToolResult, any, error) {
	b, err := marshal(v)
	if err != nil {
		return nil, nil, errors.New("internal error")
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}, nil, nil
}

// marshal is json.Marshal without HTML escaping. The answer is read by an
// agent, not put in a page, and escaping turns every < > & of a log line into
// six bytes — after the size caps above have measured it.
func marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}
