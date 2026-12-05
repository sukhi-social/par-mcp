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
	"github.com/sukhi-social/par-mcp/gateway/mockas"
)

// flowEnv is a gateway in front of examples/flow (Par, using the host API)
// and the Ruby runner, with the host API on. Its "default" root is
// root/{sub} and its "shared" root is root/shared.
type flowEnv struct {
	root     string
	resource string
	as       *mockas.Server
}

func setupFlowEnv(t *testing.T, more ...gateway.Backend) flowEnv {
	t.Helper()
	requireTools(t, "par", "ruby")
	flow, _ := filepath.Abs("../examples/flow")
	root := t.TempDir()
	os.Mkdir(filepath.Join(root, "shared"), 0o755)
	resource, as := setupWith(t, gateway.Config{
		Backends: append([]gateway.Backend{
			{Name: "flow", Command: []string{"par", "run", "--package", flow}},
			{Name: "ruby", Command: []string{"ruby", "server.rb"}, Dir: runners(t), ToolPrefix: "ruby_"},
		}, more...),
		HostAPI: true,
		Roots: map[string]string{
			"default": filepath.Join(root, "{sub}"),
			"shared":  filepath.Join(root, "shared"),
		},
	})
	return flowEnv{root, resource, as}
}

// as connects as the given subject.
func (e flowEnv) connectAs(t *testing.T, sub string) *mcp.ClientSession {
	t.Helper()
	tok, _ := e.as.Mint(sub, e.resource, []string{"mcp:tools"}, time.Hour)
	return connect(t, e.resource, tok)
}

// setupFlow connects to a flowEnv as alice. It returns alice's directory.
func setupFlow(t *testing.T, more ...gateway.Backend) (*mcp.ClientSession, string) {
	t.Helper()
	e := setupFlowEnv(t, more...)
	return e.connectAs(t, "alice"), filepath.Join(e.root, "alice")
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

// Each caller's counters live in its own directory; the shared root is shared.
func TestHostPerCallerRoots(t *testing.T) {
	e := setupFlowEnv(t)
	alice, bob := e.connectAs(t, "alice"), e.connectAs(t, "bob")
	count := func(cs *mcp.ClientSession, args map[string]any) string {
		t.Helper()
		got, isErr := callText(t, cs, "count", args)
		if isErr {
			t.Fatalf("count %v: %s", args, got)
		}
		return got
	}
	mine := map[string]any{"name": "desk"}
	shared := map[string]any{"name": "team", "shared": true}
	if a1, a2, b1 := count(alice, mine), count(alice, mine), count(bob, mine); a1 != "1" || a2 != "2" || b1 != "1" {
		t.Errorf("own counters: alice %s, %s; bob %s", a1, a2, b1)
	}
	if s1, s2 := count(alice, shared), count(bob, shared); s1 != "1" || s2 != "2" {
		t.Errorf("shared counter: alice %s, bob %s", s1, s2)
	}
	for path, want := range map[string]string{"alice/desk.count": "2", "bob/desk.count": "1", "shared/team.count": "2"} {
		if data, err := os.ReadFile(filepath.Join(e.root, path)); err != nil || string(data) != want {
			t.Errorf("%s = %q, %v; want %q", path, data, err, want)
		}
	}
	if fi, err := os.Stat(filepath.Join(e.root, "bob")); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("bob's directory: %v, %v", fi.Mode(), err)
	}
	// Climbing out of one's own directory into another's is refused.
	if got, isErr := callText(t, bob, "count", map[string]any{"name": "../alice/desk"}); !isErr || !strings.Contains(got, "leaves the root") {
		t.Errorf("bob reaching alice's desk = %q, isError %v", got, isErr)
	}
}
