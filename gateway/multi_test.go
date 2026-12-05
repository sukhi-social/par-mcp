package gateway_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sukhi-social/par-mcp/gateway"
	"github.com/sukhi-social/par-mcp/gateway/mockas"
)

func requireTools(t *testing.T, names ...string) {
	t.Helper()
	for _, n := range names {
		if _, err := exec.LookPath(n); err != nil {
			t.Skipf("%s is not installed", n)
		}
	}
}

func runners(t *testing.T) string {
	dir, _ := filepath.Abs("../examples/runners")
	return dir
}

// One gateway fronts a Par server plus runners written in Ruby and Racket.
func TestMultipleBackends(t *testing.T) {
	requireTools(t, "par", "ruby", "racket")
	dir := runners(t)
	demo, _ := filepath.Abs("../examples/gateway-demo")
	resource, as := setupWith(t, gateway.Config{Backends: []gateway.Backend{
		{Name: "flows", Command: []string{"par", "run", "--package", demo}},
		{Name: "ruby", Command: []string{"ruby", "server.rb"}, Dir: dir, ToolPrefix: "ruby_"},
		{Name: "racket", Command: []string{"racket", "server.rkt"}, Dir: dir, ToolPrefix: "racket_"},
	}, Name: "polyglot"})
	tok, _ := as.Mint("alice", resource, []string{"mcp:tools"}, time.Hour)
	cs := connect(t, resource, tok)

	if got := cs.InitializeResult().ServerInfo.Name; got != "polyglot" {
		t.Errorf("server name = %q", got)
	}
	var names []string
	for tool, err := range cs.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, tool.Name)
	}
	if got := strings.Join(names, ","); got != "echo,racket_run,ruby_run,ticks,wait,whoami" {
		t.Errorf("tools = %s", got)
	}

	call := func(name string, args map[string]any) string {
		t.Helper()
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return res.Content[0].(*mcp.TextContent).Text
	}
	if got := call("ruby_run", map[string]any{"text": "hello"}); got != "olleh (for alice)" {
		t.Errorf("ruby_run = %q (the verified caller should reach every backend)", got)
	}
	if got := call("racket_run", map[string]any{"n": 360}); got != "360 = (2 2 2 3 3 5)" {
		t.Errorf("racket_run = %q", got)
	}
	if got := call("echo", map[string]any{"text": "par"}); got != "par" {
		t.Errorf("echo = %q", got)
	}
}

// Two backends offering the same tool name is a startup error, naming both.
func TestDuplicateToolNames(t *testing.T) {
	requireTools(t, "ruby")
	dir := runners(t)
	as, _ := mockas.New("http://127.0.0.1:1")
	_, err := gateway.New(context.Background(), gateway.Config{
		Backends: []gateway.Backend{
			{Name: "first", Command: []string{"ruby", "server.rb"}, Dir: dir},
			{Name: "second", Command: []string{"ruby", "server.rb"}, Dir: dir},
		},
		Resource: "http://127.0.0.1:1/mcp",
		Issuer:   as.Issuer,
		JWKSURL:  jwksURL(t, as),
	})
	if err == nil || !strings.Contains(err.Error(), `"run" is provided by both "first" and "second"`) {
		t.Fatalf("err = %v", err)
	}
}
