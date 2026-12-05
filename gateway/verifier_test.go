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
	"testing"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sukhi-social/par-mcp/gateway"
)

// opaqueTokens is a stand-in for an authorization server's token store: opaque
// "a_..." tokens with no expiry, looked up instead of verified as JWTs.
var opaqueTokens = map[string]*auth.TokenInfo{
	"a_alice":   {UserID: "alice", Scopes: []string{"mcp:tools"}},
	"a_noscope": {UserID: "bob", Scopes: []string{}},
}

func lookup(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	if ti, ok := opaqueTokens[token]; ok {
		return ti, nil
	}
	return nil, fmt.Errorf("unknown token: %w", auth.ErrInvalidToken)
}

// A custom Verifier needs no Issuer and no JWKS: there is no authorization
// server running in this test at all.
func TestCustomVerifier(t *testing.T) {
	if _, err := exec.LookPath("par"); err != nil {
		t.Skip("par is not installed")
	}
	demo, _ := filepath.Abs("../examples/gateway-demo")
	gwTS := httptest.NewUnstartedServer(nil)
	resource := "http://" + gwTS.Listener.Addr().String() + "/mcp"
	g, err := gateway.New(context.Background(), gateway.Config{
		ParCommand:             []string{"par", "run", "--package", demo},
		Resource:               resource,
		Scopes:                 []string{"mcp:tools"},
		Verifier:               lookup,
		AllowMissingExpiration: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	gwTS.Config.Handler = g.Handler()
	gwTS.Start()
	t.Cleanup(gwTS.Close)

	for _, c := range []struct {
		token  string
		status int
	}{{"", 401}, {"a_unknown", 401}, {"a_noscope", 403}, {"a_alice", 200}} {
		if resp := post(t, resource, c.token); resp.StatusCode != c.status {
			t.Errorf("token %q: got %d, want %d", c.token, resp.StatusCode, c.status)
		}
	}

	cs := connect(t, resource, "a_alice")
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "whoami"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := res.Content[0].(*mcp.TextContent).Text, "You are alice (scopes: mcp:tools)."; got != want {
		t.Errorf("whoami = %q, want %q", got, want)
	}

	// Without an Issuer, the metadata names no authorization server.
	resp, err := http.Get(strings.TrimSuffix(resource, "/mcp") + "/.well-known/oauth-protected-resource/mcp")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var meta map[string]any
	json.NewDecoder(resp.Body).Decode(&meta)
	if meta["resource"] != resource || meta["authorization_servers"] != nil {
		t.Errorf("metadata = %v", meta)
	}
}

// Tokens without an expiry are still rejected unless AllowMissingExpiration is set.
func TestCustomVerifierRequiresExpirationByDefault(t *testing.T) {
	if _, err := exec.LookPath("par"); err != nil {
		t.Skip("par is not installed")
	}
	demo, _ := filepath.Abs("../examples/gateway-demo")
	gwTS := httptest.NewUnstartedServer(nil)
	resource := "http://" + gwTS.Listener.Addr().String() + "/mcp"
	g, err := gateway.New(context.Background(), gateway.Config{
		ParCommand: []string{"par", "run", "--package", demo},
		Resource:   resource,
		Verifier:   lookup,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	gwTS.Config.Handler = g.Handler()
	gwTS.Start()
	t.Cleanup(gwTS.Close)
	if resp := post(t, resource, "a_alice"); resp.StatusCode != 401 {
		t.Errorf("token without expiry: got %d, want 401", resp.StatusCode)
	}
}

func TestIssuerRequiredWithoutVerifier(t *testing.T) {
	_, err := gateway.New(context.Background(), gateway.Config{
		ParCommand: []string{"true"},
		Resource:   "http://localhost/mcp",
	})
	if err == nil || !strings.Contains(err.Error(), "Issuer") {
		t.Errorf("err = %v", err)
	}
}
