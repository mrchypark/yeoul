package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mrchypark/yeoul/pkg/yeoul"
)

func TestMCPStdioServerLifecycleAndTools(t *testing.T) {
	ctx := context.Background()
	eng, err := yeoul.Open(ctx, yeoul.Config{
		Driver:          yeoul.StorageDriverLattice,
		DatabasePath:    filepath.Join(t.TempDir(), "mcp.ltdb"),
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close(ctx) }()

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"yeoul_ingest_episode","arguments":{"id":"ep_mcp_1","kind":"note","content":"MCP server uses stdio JSON-RPC"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"yeoul_search","arguments":{"query_text":"stdio JSON-RPC"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"yeoul_briefing","arguments":{}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := serveMCP(ctx, eng, mcpOptions{}, strings.NewReader(input), &out); err != nil {
		t.Fatalf("serveMCP: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("expected 5 responses (notification skipped), got %d:\n%s", len(lines), out.String())
	}

	var listResp struct {
		Result struct {
			Tools []mcpToolSpec `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &listResp); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	if len(listResp.Result.Tools) != 14 {
		t.Fatalf("tools/list count = %d, want 14", len(listResp.Result.Tools))
	}
	if !strings.Contains(lines[3], "ep_mcp_1") {
		t.Fatalf("yeoul_search response did not contain ep_mcp_1: %s", lines[3])
	}

	// Verify --read-only hides write tools and rejects direct write calls.
	roInput := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"yeoul_ingest_episode","arguments":{"kind":"note","content":"blocked"}}}`,
	}, "\n") + "\n"
	var roOut bytes.Buffer
	if err := serveMCP(ctx, eng, mcpOptions{ReadOnly: true}, strings.NewReader(roInput), &roOut); err != nil {
		t.Fatalf("serveMCP(read-only): %v", err)
	}
	roLines := strings.Split(strings.TrimSpace(roOut.String()), "\n")
	if len(roLines) != 2 {
		t.Fatalf("expected 2 read-only responses, got %d", len(roLines))
	}
	var roList struct {
		Result struct {
			Tools []mcpToolSpec `json:"tools"`
		} `json:"result"`
	}
	_ = json.Unmarshal([]byte(roLines[0]), &roList)
	if len(roList.Result.Tools) != 9 {
		t.Fatalf("read-only tools count = %d, want 9", len(roList.Result.Tools))
	}
	if !strings.Contains(roLines[1], `"isError":true`) {
		t.Fatalf("expected read-only write call to return isError=true, got %s", roLines[1])
	}

	// Verify yeoul_provenance uses kind/id matching ProvenanceRequest and unknown tool returns -32602.
	provInput := strings.Join([]string{
		`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"yeoul_provenance","arguments":{"kind":"episode","id":"ep_mcp_1"}}}`,
		`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"yeoul_unknown_tool","arguments":{}}}`,
	}, "\n") + "\n"
	var provOut bytes.Buffer
	if err := serveMCP(ctx, eng, mcpOptions{}, strings.NewReader(provInput), &provOut); err != nil {
		t.Fatalf("serveMCP(prov): %v", err)
	}
	provLines := strings.Split(strings.TrimSpace(provOut.String()), "\n")
	if len(provLines) != 2 || strings.Contains(provLines[0], `"isError":true`) || !strings.Contains(provLines[0], "ep_mcp_1") {
		t.Fatalf("yeoul_provenance failed: %s", provOut.String())
	}
	if !strings.Contains(provLines[1], `-32602`) {
		t.Fatalf("expected unknown tool to return -32602, got %s", provLines[1])
	}
}
