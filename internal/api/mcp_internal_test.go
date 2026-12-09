package api

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/yeti-switch/vlui/internal/auth"
	"github.com/yeti-switch/vlui/internal/config"
)

// The SDK checks a shared tool's `tool` argument against the ids in its schema
// before vlui sees the call, so an end-to-end test cannot reach the check
// behind it. That check is what holds if the schema and the config ever
// disagree, so it is tested here, directly.
func TestScopeRefusesWhatAgentsAreNotOffered(t *testing.T) {
	cfg := config.Default()
	cfg.Auth.Enabled = true
	cfg.Tools = []config.Tool{
		{ID: "open", Query: "a:b"},
		{ID: "agents", Query: "c:d", MCPAllowed: true},
		{ID: "staff", Query: "e:f", MCPAllowed: true, AllowedGroups: []string{"staff"}},
	}
	s := New(cfg, nil, nil, nil, slog.New(slog.DiscardHandler), "test", "")
	ctx := auth.WithUser(context.Background(), auth.User{Subject: "u", Groups: []string{"noc"}})

	for id, want := range map[string]string{
		"open":    "mcp_allowed",
		"staff":   "restricted",
		"missing": "unknown tool",
	} {
		_, err := s.scope(ctx, id, "*", "", "")
		var te *toolError
		if !errors.As(err, &te) || !strings.Contains(te.msg, want) {
			t.Errorf("scope(%q) = %v, want a refusal mentioning %q", id, err, want)
		}
	}

	// The default is the first tool offered to agents, not the rail's first.
	sc, err := s.scope(ctx, "", "*", "", "")
	if err != nil || sc.tool == nil || sc.tool.ID != "agents" {
		t.Errorf("scope(\"\") = %+v, %v; want the agents tool", sc.tool, err)
	}

	// With no rail at all there is nothing to scope to, so nothing is read.
	s.cfg.Tools = nil
	if _, err := s.scope(ctx, "", "*", "", ""); err == nil {
		t.Error("scope with no rail tools succeeded")
	}
}

// A panic in a tool is a failed call, not a dead process: the SDK runs tools
// out of reach of the router's Recoverer.
func TestGuardRecoversAPanic(t *testing.T) {
	s := New(config.Default(), nil, nil, nil, slog.New(slog.DiscardHandler), "test", "")
	h := guard(s, "boom", func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		panic("boom")
	})
	if _, _, err := h(context.Background(), nil, struct{}{}); err == nil || err.Error() != "internal error" {
		t.Errorf("err = %v, want internal error", err)
	}
}
