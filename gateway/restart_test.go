package gateway_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sukhi-social/par-mcp/gateway"
)

// A backend that dies is started again, and its tool list is refreshed.
func TestBackendRestarts(t *testing.T) {
	requireTools(t, "par", "ruby")
	script, _ := filepath.Abs("testdata/flaky.rb")
	state := filepath.Join(t.TempDir(), "gen")
	demo, _ := filepath.Abs("../examples/gateway-demo")
	resource, as := setupWith(t, gateway.Config{Backends: []gateway.Backend{
		{Name: "demo", Command: []string{"par", "run", "--package", demo}},
		{Name: "flaky", Command: []string{"ruby", script, state}},
	}})
	tok, _ := as.Mint("alice", resource, []string{"mcp:tools"}, time.Hour)
	cs := connect(t, resource, tok)
	ctx := context.Background()

	tools := func() []string {
		var names []string
		for tool, err := range cs.Tools(ctx, nil) {
			if err != nil {
				t.Fatal(err)
			}
			names = append(names, tool.Name)
		}
		return names
	}
	if got := tools(); !slices.Contains(got, "gen_1") {
		t.Fatalf("tools = %v", got)
	}
	first, _ := callText(t, cs, "pid", nil)

	// The crashing call itself fails; that is expected.
	cs.CallTool(ctx, &mcp.CallToolParams{Name: "crash"})

	deadline := time.Now().Add(10 * time.Second)
	var second string
	for time.Now().Before(deadline) {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "pid"})
		if err == nil && !res.IsError {
			second = res.Content[0].(*mcp.TextContent).Text
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if second == "" || second == first {
		t.Fatalf("pid after crash = %q (before: %q)", second, first)
	}
	got := tools()
	if slices.Contains(got, "gen_1") || !slices.Contains(got, "gen_2") {
		t.Errorf("tools after restart = %v, want gen_2 instead of gen_1", got)
	}
	// The other backend was not disturbed.
	if got, _ := callText(t, cs, "echo", map[string]any{"text": "still here"}); got != "still here" {
		t.Errorf("echo = %q", got)
	}
}

// Close doesn't wait for calls that are still running: it cancels them.
func TestCloseCancelsCallsInFlight(t *testing.T) {
	requireTools(t, "ruby")
	script, _ := filepath.Abs("testdata/flaky.rb")
	gwTS := httptest.NewUnstartedServer(nil)
	resource := "http://" + gwTS.Listener.Addr().String() + "/mcp"
	g, err := gateway.New(context.Background(), gateway.Config{
		Backends: []gateway.Backend{{Name: "flaky", Command: []string{"ruby", script, filepath.Join(t.TempDir(), "gen")}}},
		Resource: resource,
		Verifier: func(context.Context, string, *http.Request) (*auth.TokenInfo, error) {
			return &auth.TokenInfo{UserID: "alice", Expiration: time.Now().Add(time.Hour)}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	gwTS.Config.Handler = g.Handler()
	gwTS.Start()
	defer gwTS.Close()
	cs := connect(t, resource, "any")

	errc := make(chan error, 1)
	go func() {
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "slow", Arguments: map[string]any{"seconds": 120}})
		if err == nil && !res.IsError {
			err = errors.New("the slow call succeeded")
		} else {
			err = nil
		}
		errc <- err
	}()
	time.Sleep(500 * time.Millisecond)
	start := time.Now()
	g.Close()
	if d := time.Since(start); d > 8*time.Second {
		t.Errorf("Close took %v with a call in flight", d)
	}
	select {
	case err := <-errc:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the call in flight did not end")
	}
}
