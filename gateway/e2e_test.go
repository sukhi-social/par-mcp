package gateway_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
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
	resource := "http://" + gwTS.Listener.Addr().String() + "/mcp"
	demo, _ := filepath.Abs("../examples/gateway-demo")
	g, err := gateway.New(ctx, gateway.Config{
		ParCommand: []string{"par", "run", "--package", demo},
		Resource:   resource,
		Issuer:     as.Issuer, // JWKS discovered from issuer metadata
		Scopes:     []string{"mcp:tools"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	gwTS.Config.Handler = g.Handler()
	gwTS.Start()
	t.Cleanup(gwTS.Close)
	return resource, as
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
	if strings.Join(names, ",") != "echo,whoami" {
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
