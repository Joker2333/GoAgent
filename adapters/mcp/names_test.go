package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func namedSnapshot(name string) *Client {
	ready := make(chan struct{})
	close(ready)
	return &Client{done: make(chan struct{}), discoveryStarted: true, discoveryDone: ready,
		discovered: []remoteTool{{Name: name, InputSchema: json.RawMessage(`{"type":"object"}`)}}}
}

func TestGeneratedNamesFitBundledModelProtocols(t *testing.T) {
	remote := "read"
	namespace := strings.Repeat("n", 64-len("mcp____")-len(remote))
	tools, err := namedSnapshot(remote).Tools(context.Background(), ToolOptions{Namespace: namespace, Version: "host-v1"})
	if err != nil || len(tools) != 1 || len(tools[0].Definition().Name) != 64 {
		t.Fatal("boundary name rejected", tools, err)
	}
	for _, tc := range []struct{ namespace, remote string }{{namespace + "x", remote}, {"test", strings.Repeat("r", 64)}} {
		if _, err := namedSnapshot(tc.remote).Tools(context.Background(), ToolOptions{Namespace: tc.namespace, Version: "host-v1"}); err == nil {
			t.Fatal("unusable provider name accepted", tc)
		}
	}
}
