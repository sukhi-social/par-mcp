package gateway_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sukhi-social/par-mcp/gateway"
)

// setupFlow fronts examples/flow (Par, using the host API) and the Ruby
// runner, with the host API on and a fresh root directory.
func setupFlow(t *testing.T, more ...gateway.Backend) (*mcp.ClientSession, string) {
	t.Helper()
	requireTools(t, "par", "ruby")
	flow, _ := filepath.Abs("../examples/flow")
	root := t.TempDir()
	resource, as := setupWith(t, gateway.Config{
		Backends: append([]gateway.Backend{
			{Name: "flow", Command: []string{"par", "run", "--package", flow}},
			{Name: "ruby", Command: []string{"ruby", "server.rb"}, Dir: runners(t), ToolPrefix: "ruby_"},
		}, more...),
		HostAPI: true,
		Root:    root,
	})
	tok, _ := as.Mint("alice", resource, []string{"mcp:tools"}, time.Hour)
	return connect(t, resource, tok), root
}

func callText(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return res.Content[0].(*mcp.TextContent).Text, res.IsError
}

// A Par tool calls a Ruby tool through the gateway, as the same caller.
func TestHostCallsAnotherBackend(t *testing.T) {
	cs, _ := setupFlow(t)
	var names []string
	for tool, err := range cs.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, tool.Name)
	}
	if got := strings.Join(names, ","); got != "count,relay,ruby_run" {
		t.Errorf("tools = %s (host.* tools must not be visible to clients)", got)
	}

	got, isErr := callText(t, cs, "relay", map[string]any{"tool": "ruby_run", "arguments": map[string]any{"text": "abc"}})
	if isErr || got != "cba (for alice)" {
		t.Errorf("relay = %q, isError %v", got, isErr)
	}
	// A Par tool can call another tool of the same Par process: the server
	// keeps taking requests while a tool waits (regression test for Stdio).
	got, isErr = callText(t, cs, "relay", map[string]any{"tool": "count", "arguments": map[string]any{"name": "self"}})
	if isErr || got != "1" {
		t.Errorf("relay to the same backend = %q, isError %v", got, isErr)
	}
	// Errors from the callee come back as tool errors.
	got, isErr = callText(t, cs, "relay", map[string]any{"tool": "ruby_run", "arguments": map[string]any{"text": 1}})
	if !isErr || got != "text must be a string" {
		t.Errorf("relay error = %q, isError %v", got, isErr)
	}
	got, isErr = callText(t, cs, "relay", map[string]any{"tool": "nope", "arguments": map[string]any{}})
	if !isErr || !strings.Contains(got, "nope") {
		t.Errorf("unknown tool = %q, isError %v", got, isErr)
	}
}

// A cycle of host calls stops at MaxCallDepth.
func TestHostCallDepth(t *testing.T) {
	cs, _ := setupFlow(t)
	args := map[string]any{"tool": "ruby_run", "arguments": map[string]any{"text": "deep"}}
	for range gateway.MaxCallDepth - 1 {
		args = map[string]any{"tool": "relay", "arguments": args}
	}
	if got, isErr := callText(t, cs, "relay", args); isErr || got != "peed (for alice)" {
		t.Errorf("at the limit: %q, isError %v", got, isErr)
	}
	args = map[string]any{"tool": "relay", "arguments": args}
	if got, isErr := callText(t, cs, "relay", args); !isErr || !strings.Contains(got, "nested more than 8") {
		t.Errorf("over the limit: %q, isError %v", got, isErr)
	}
}

// Concurrent read-modify-write calls in Par lose no updates thanks to
// host.lock, and the file lands under the root via host.resolve_path.
func TestHostLockAndResolvePath(t *testing.T) {
	cs, root := setupFlow(t)
	const n = 8
	results := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, isErr := callText(t, cs, "count", map[string]any{"name": "visits"})
			if isErr {
				t.Errorf("count: %s", got)
			}
			results[i], _ = strconv.Atoi(got)
		}()
	}
	wg.Wait()
	slices.Sort(results)
	for i, r := range results {
		if r != i+1 {
			t.Fatalf("results = %v, want 1..%d", results, n)
		}
	}
	data, err := os.ReadFile(filepath.Join(root, "visits.count"))
	if err != nil || string(data) != fmt.Sprint(n) {
		t.Errorf("file = %q, %v", data, err)
	}
	if got, isErr := callText(t, cs, "count", map[string]any{"name": "../outside"}); !isErr || !strings.Contains(got, "leaves the root") {
		t.Errorf("escape = %q, isError %v", got, isErr)
	}
}

// Par's HTTP client gives up after 10 seconds without a byte; the host API
// keeps slow calls alive with newlines, so a Par tool can wait for a slow
// tool of another backend.
func TestHostSlowCall(t *testing.T) {
	script, _ := filepath.Abs("testdata/flaky.rb")
	cs, _ := setupFlow(t, gateway.Backend{
		Name: "flaky", Command: []string{"ruby", script, filepath.Join(t.TempDir(), "gen")}, ToolPrefix: "flaky_",
	})
	start := time.Now()
	got, isErr := callText(t, cs, "relay", map[string]any{"tool": "flaky_slow", "arguments": map[string]any{"seconds": 12}})
	if isErr || got != "slept 12.0" {
		t.Errorf("relay to a 12 s tool = %q, isError %v", got, isErr)
	}
	if d := time.Since(start); d < 12*time.Second {
		t.Errorf("returned after %s", d)
	}
}
