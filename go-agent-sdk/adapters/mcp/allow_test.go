package mcp

import (
	"context"
	"strings"
	"testing"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

// A server with a large catalog is usable while the host exposes a reviewed
// subset: only allowed tools count against MaxTools, only they are
// materialized, and an allowed name the server does not offer is an error
// rather than a silent gap. Effects may still describe tools outside Allow.
func TestHostAllowlistBoundsExposureNotTheCatalog(t *testing.T) {
	// The fixture offers two tools (write, read) over two pages; without the
	// allowlist one tool over the bound is a discovery error.
	c, _ := newFixture(t, "", func(c *StdioConfig) { c.MaxTools = 1 })
	if _, err := c.Tools(context.Background(), ToolOptions{Namespace: "test", Version: "host-v1"}); err == nil || !strings.Contains(err.Error(), "tool count exceeds limit") {
		t.Fatalf("catalog over the bound must fail without an allowlist: %v", err)
	}
	c2, _ := newFixture(t, "", func(c *StdioConfig) { c.MaxTools = 1 })
	tools, err := c2.Tools(context.Background(), ToolOptions{Namespace: "test", Version: "host-v1",
		Effects: map[string]agent.Effect{"read": agent.ReadOnly, "write": agent.NonIdempotent},
		Allow:   map[string]bool{"read": true}})
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 1 || tools[0].Definition().Name != "mcp__test__read" || tools[0].Definition().Effect != agent.ReadOnly {
		t.Fatalf("only the allowed tool may be materialized: %+v", tools)
	}
	if res, err := callTool(t, tools[0], "ok", 1); err != nil || res.Error != nil {
		t.Fatalf("allowed tool must still be callable: %+v %v", res, err)
	}
	c3, _ := newFixture(t, "", nil)
	_, err = c3.Tools(context.Background(), ToolOptions{Namespace: "test", Version: "host-v1", Allow: map[string]bool{"missing": true}})
	if err == nil || !strings.Contains(err.Error(), "allowlist references undiscovered tool") {
		t.Fatalf("an allowed name the server does not offer must fail assembly: %v", err)
	}
	c4, _ := newFixture(t, "", nil)
	if _, err := c4.Tools(context.Background(), ToolOptions{Namespace: "test", Version: "host-v1", Allow: map[string]bool{"unsafe.name": true}}); err == nil {
		t.Fatal("an unsafe allowlist entry must be rejected")
	}
}
