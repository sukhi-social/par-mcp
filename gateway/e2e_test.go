package gateway_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sukhi-social/par-mcp/gateway"
	"github.com/sukhi-social/par-mcp/gateway/mockas"
)

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// setup starts the mock authorization server and a gateway in front of
// examples/gateway-demo. It returns the MCP endpoint URL and the AS.
func setup(t *testing.T) (string, *mockas.Server) {
	t.Helper()
	if _, err := exec.LookPath("par"); err != nil {
		t.Skip("par is not installed")
	}
	demo, _ := filepath.Abs("../examples/gateway-demo")
	return setupWith(t, gateway.Config{ParCommand: []string{"par", "run", "--package", demo}})
}

// setupWith starts the mock authorization server and a gateway with cfg's
// backends, filling in Resource, Issuer (JWKS discovered from it) and Scopes.
func setupWith(t *testing.T, cfg gateway.Config) (string, *mockas.Server) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	asTS := httptest.NewUnstartedServer(nil)
	as, err := mockas.New("http://" + asTS.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	asTS.Config.Handler = as.Handler()
	asTS.Start()
	t.Cleanup(asTS.Close)

	gwTS := httptest.NewUnstartedServer(nil)
	cfg.Resource = "http://" + gwTS.Listener.Addr().String() + "/mcp"
	cfg.Issuer = as.Issuer
	cfg.Scopes = []string{"mcp:tools"}
	g, err := gateway.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	gwTS.Config.Handler = g.Handler()
	gwTS.Start()
	t.Cleanup(gwTS.Close)
	// Runs before gwTS.Close, which waits for in-flight requests: stopping
	// the backends first ends them even if a test failed mid-call.
	t.Cleanup(func() { g.Close() })
	return cfg.Resource, as
}

// jwksURL serves as's JWK Set and returns its URL, for tests that don't
// need the whole authorization server.
func jwksURL(t *testing.T, as *mockas.Server) string {
	t.Helper()
	ts := httptest.NewServer(as.Handler())
	t.Cleanup(ts.Close)
	return ts.URL + "/jwks"
}

func post(t *testing.T, url, token string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("POST", url, strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func TestProtectedResourceMetadata(t *testing.T) {
	resource, as := setup(t)
	base := strings.TrimSuffix(resource, "/mcp")
	for _, path := range []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-protected-resource"} {
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		var meta struct {
			Resource             string   `json:"resource"`
			AuthorizationServers []string `json:"authorization_servers"`
		}
		json.NewDecoder(resp.Body).Decode(&meta)
		resp.Body.Close()
		if resp.StatusCode != 200 || meta.Resource != resource || len(meta.AuthorizationServers) != 1 || meta.AuthorizationServers[0] != as.Issuer {
			t.Errorf("%s: status %d, metadata %+v", path, resp.StatusCode, meta)
		}
	}
}

func TestRejectsBadTokens(t *testing.T) {
	resource, as := setup(t)
	mint := func(aud string, scopes []string, ttl time.Duration) string {
		tok, err := as.Mint("alice", aud, scopes, ttl)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	other, _ := mockas.New(as.Issuer) // same issuer name, different key
	forged, _ := other.Mint("alice", resource, []string{"mcp:tools"}, time.Hour)

	cases := []struct {
		name   string
		token  string
		status int
	}{
		{"no token", "", 401},
		{"garbage", "not-a-jwt", 401},
		{"wrong audience", mint("http://elsewhere/mcp", []string{"mcp:tools"}, time.Hour), 401},
		{"expired", mint(resource, []string{"mcp:tools"}, -time.Minute), 401},
		{"forged signature", forged, 401},
		{"missing scope", mint(resource, []string{"other"}, time.Hour), 403},
		{"valid", mint(resource, []string{"mcp:tools"}, time.Hour), 200},
	}
	for _, c := range cases {
		resp := post(t, resource, c.token)
		if resp.StatusCode != c.status {
			t.Errorf("%s: got %d, want %d", c.name, resp.StatusCode, c.status)
		}
		if c.status == 401 {
			if h := resp.Header.Get("WWW-Authenticate"); !strings.Contains(h, "resource_metadata=") {
				t.Errorf("%s: WWW-Authenticate = %q", c.name, h)
			}
		}
	}
}

func TestToolsThroughGateway(t *testing.T) {
	resource, as := setup(t)
	tok, _ := as.Mint("alice", resource, []string{"mcp:tools", "extra"}, time.Hour)

	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "0"}, nil)
	cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   resource,
		HTTPClient: &http.Client{Transport: bearer{tok}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	var names []string
	for tool, err := range cs.Tools(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, tool.Name)
	}
	if strings.Join(names, ",") != "echo,ticks,wait,whoami" {
		t.Errorf("tools = %v", names)
	}

	text := func(params *mcp.CallToolParams) string {
		t.Helper()
		res, err := cs.CallTool(ctx, params)
		if err != nil {
			t.Fatal(err)
		}
		return res.Content[0].(*mcp.TextContent).Text
	}
	if got := text(&mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"text": "こんにちは"}}); got != "こんにちは" {
		t.Errorf("echo = %q", got)
	}
	want := "You are alice (scopes: mcp:tools extra)."
	if got := text(&mcp.CallToolParams{Name: "whoami"}); got != want {
		t.Errorf("whoami = %q", got)
	}
	// A client cannot impersonate someone else through _meta.
	spoof := mcp.Meta{gateway.MetaKey: map[string]any{"sub": "mallory", "scopes": []string{"admin"}}}
	if got := text(&mcp.CallToolParams{Name: "whoami", Meta: spoof}); got != want {
		t.Errorf("spoofed whoami = %q", got)
	}
}

// A long call reports progress through the gateway with the client's own token,
// and doesn't hold up other calls on the same Par process.
func TestLongCallProgressAndConcurrency(t *testing.T) {
	resource, as := setup(t)
	tok, _ := as.Mint("alice", resource, []string{"mcp:tools"}, time.Hour)

	var mu sync.Mutex
	var progress []*mcp.ProgressNotificationParams
	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "0"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			mu.Lock()
			progress = append(progress, req.Params)
			mu.Unlock()
		},
	})
	cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   resource,
		HTTPClient: &http.Client{Transport: bearer{tok}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	type outcome struct {
		res *mcp.CallToolResult
		err error
		at  time.Duration
	}
	start := time.Now()
	waited := make(chan outcome, 1)
	go func() {
		params := &mcp.CallToolParams{Name: "wait", Arguments: map[string]any{"seconds": 3}}
		params.SetProgressToken("client-token-42")
		res, err := cs.CallTool(ctx, params)
		waited <- outcome{res, err, time.Since(start)}
	}()

	time.Sleep(300 * time.Millisecond) // let the wait start first
	echoStart := time.Now()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"text": "not blocked"}})
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(echoStart); d > 1500*time.Millisecond {
		t.Errorf("echo took %v while wait was running; calls are being serialized", d)
	}
	if got := res.Content[0].(*mcp.TextContent).Text; got != "not blocked" {
		t.Errorf("echo = %q", got)
	}

	w := <-waited
	if w.err != nil {
		t.Fatal(w.err)
	}
	if got := w.res.Content[0].(*mcp.TextContent).Text; got != "Waited 3 seconds." {
		t.Errorf("wait = %q", got)
	}
	if w.at < 3*time.Second {
		t.Errorf("wait returned after %v, before 3s", w.at)
	}

	mu.Lock()
	defer mu.Unlock()
	// The SDK handles notifications concurrently with responses, so the last
	// progress notification can lose the race with the result and is then
	// dropped (progress must not be sent after completion). Expect at least the
	// earlier ones, in order, with the client's token.
	if len(progress) < 2 || len(progress) > 3 {
		t.Fatalf("got %d progress notifications, want 2 or 3: %+v", len(progress), progress)
	}
	for i, p := range progress {
		if p.ProgressToken != "client-token-42" || p.Progress != float64(i+1) || p.Message != fmt.Sprintf("%d/3 seconds", i+1) {
			t.Errorf("progress[%d] = %+v", i, p)
		}
	}
}

func connect(t *testing.T, resource, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "0"}, nil)
	cs, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   resource,
		HTTPClient: &http.Client{Transport: bearer{token}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// The demo's background clock keeps counting between calls, and tools see it.
func TestBackgroundWorker(t *testing.T) {
	resource, as := setup(t)
	tok, _ := as.Mint("alice", resource, []string{"mcp:tools"}, time.Hour)
	cs := connect(t, resource, tok)

	ticks := func() int {
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "ticks"})
		if err != nil {
			t.Fatal(err)
		}
		var n int
		text := res.Content[0].(*mcp.TextContent).Text
		if _, err := fmt.Sscanf(text, "The clock has ticked %d times.", &n); err != nil {
			t.Fatalf("ticks = %q", text)
		}
		return n
	}
	first := ticks()
	time.Sleep(2500 * time.Millisecond)
	second := ticks()
	if d := second - first; d < 2 || d > 3 {
		t.Errorf("clock advanced by %d in 2.5s (from %d to %d), want 2 or 3", d, first, second)
	}
}

// Closing the gateway closes Par's stdin; Par stops its workers at their next
// checkpoint and exits, well before the SDK would resort to SIGTERM (5s).
func TestShutdownIsPrompt(t *testing.T) {
	if _, err := exec.LookPath("par"); err != nil {
		t.Skip("par is not installed")
	}
	as, _ := mockas.New("http://127.0.0.1:1") // the JWKS URL is given, so the issuer isn't contacted
	demo, _ := filepath.Abs("../examples/gateway-demo")
	g, err := gateway.New(context.Background(), gateway.Config{
		ParCommand: []string{"par", "run", "--package", demo},
		Resource:   "http://127.0.0.1:1/mcp",
		Issuer:     as.Issuer,
		JWKSURL:    jwksURL(t, as),
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond) // let the clock tick a little
	start := time.Now()
	g.Close()
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("Close took %v; Par didn't exit on its own", d)
	}
}
