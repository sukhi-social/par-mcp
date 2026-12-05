// Package gateway fronts a stdio MCP server written in Par with an
// OAuth-protected Streamable HTTP endpoint, using the official Go SDK.
//
// The gateway starts the Par server as a child process, mirrors its tools, and
// forwards every tools/call over stdio. It acts as an OAuth 2.1 resource server:
// it serves RFC 9728 protected resource metadata, rejects requests without a
// valid bearer token (401 + WWW-Authenticate), and verifies JWT access tokens
// against the authorization server's JWKS, including the audience (RFC 8707).
//
// The caller's identity is passed to Par in the request's _meta under MetaKey.
// The token itself is never forwarded.
//
// Progress notifications from Par are relayed to the client that made the
// call, with the client's own progress token. Calls are forwarded concurrently.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// MetaKey is the _meta key under which the gateway passes the authenticated
// caller to Par: {"sub": "...", "scopes": ["..."]}.
const MetaKey = "io.github.par-mcp/auth"

// Config configures a Gateway.
type Config struct {
	// ParCommand starts the Par MCP server, e.g. {"par", "run", "--package", "examples/echo"}.
	ParCommand []string
	// Resource is the canonical URL of the MCP endpoint, e.g. "https://mcp.example.com/mcp".
	// Access tokens must carry it in their "aud" claim.
	Resource string
	// Issuer is the authorization server's issuer identifier.
	Issuer string
	// JWKSURL is the authorization server's JWK Set. If empty, it is discovered
	// from the issuer's metadata (RFC 8414 / OpenID Connect Discovery).
	JWKSURL string
	// Scopes are required on every request. ScopesSupported is advertised in the metadata.
	Scopes          []string
	ScopesSupported []string
	// HTTPClient is used for discovery and JWKS fetches. Defaults to http.DefaultClient.
	HTTPClient *http.Client
	Logger     *slog.Logger
}

// Gateway is a running gateway.
type Gateway struct {
	cfg     Config
	name    string
	par     *mcp.ClientSession
	server  *mcp.Server
	handler http.Handler
}

// New starts the Par server, mirrors its tools and builds the HTTP handler.
// Cancelling ctx stops background JWKS refreshes; call Close to stop Par.
func New(ctx context.Context, cfg Config) (*Gateway, error) {
	if len(cfg.ParCommand) == 0 || cfg.Resource == "" || cfg.Issuer == "" {
		return nil, errors.New("gateway: ParCommand, Resource and Issuer are required")
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = http.DefaultClient
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.JWKSURL == "" {
		meta, err := auth.GetAuthServerMetadata(ctx, cfg.Issuer, cfg.HTTPClient)
		if err != nil {
			return nil, fmt.Errorf("gateway: discovering issuer metadata: %w", err)
		}
		if meta == nil || meta.JWKSURI == "" {
			return nil, errors.New("gateway: issuer metadata has no jwks_uri; set JWKSURL")
		}
		cfg.JWKSURL = meta.JWKSURI
	}
	verifier, err := NewJWTVerifier(ctx, cfg.JWKSURL, cfg.Issuer, cfg.Resource)
	if err != nil {
		return nil, err
	}

	relay := newProgressRelay(cfg.Logger)
	client := mcp.NewClient(&mcp.Implementation{Name: "par-mcp-gateway", Version: "0.1.0"}, &mcp.ClientOptions{
		ProgressNotificationHandler: relay.deliver,
	})
	cmd := exec.Command(cfg.ParCommand[0], cfg.ParCommand[1:]...)
	par, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		return nil, fmt.Errorf("gateway: starting Par server: %w", err)
	}

	info := par.InitializeResult()
	server := mcp.NewServer(&mcp.Implementation{
		Name:    info.ServerInfo.Name,
		Version: info.ServerInfo.Version,
	}, &mcp.ServerOptions{Instructions: info.Instructions, Logger: cfg.Logger})

	for tool, err := range par.Tools(ctx, nil) {
		if err != nil {
			par.Close()
			return nil, fmt.Errorf("gateway: listing Par tools: %w", err)
		}
		server.AddTool(tool, relay.forward(par, tool.Name))
		cfg.Logger.Info("mirrored tool", "name", tool.Name)
	}

	g := &Gateway{cfg: cfg, name: info.ServerInfo.Name, par: par, server: server}
	g.handler = g.buildHandler(verifier.Verify)
	return g, nil
}

// Handler serves /mcp and the protected resource metadata.
func (g *Gateway) Handler() http.Handler { return g.handler }

// Close stops the Par server.
func (g *Gateway) Close() error { return g.par.Close() }

func (g *Gateway) buildHandler(verify auth.TokenVerifier) http.Handler {
	resource, _ := url.Parse(g.cfg.Resource)
	metadataPath := "/.well-known/oauth-protected-resource" + strings.TrimSuffix(resource.Path, "/")
	metadataURL := (&url.URL{Scheme: resource.Scheme, Host: resource.Host, Path: metadataPath}).String()

	scopes := g.cfg.ScopesSupported
	if len(scopes) == 0 {
		scopes = g.cfg.Scopes
	}
	metadata := auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource:               g.cfg.Resource,
		AuthorizationServers:   []string{g.cfg.Issuer},
		ScopesSupported:        scopes,
		BearerMethodsSupported: []string{"header"},
		ResourceName:           g.name,
	})

	mcpHandler := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return g.server },
		&mcp.StreamableHTTPOptions{Stateless: true, Logger: g.cfg.Logger},
	)
	requireToken := auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: metadataURL,
		Scopes:              g.cfg.Scopes,
	})

	mux := http.NewServeMux()
	mux.Handle(metadataPath, metadata)
	// Also serve the root well-known path, for clients that don't insert the resource path.
	if metadataPath != "/.well-known/oauth-protected-resource" {
		mux.Handle("/.well-known/oauth-protected-resource", metadata)
	}
	mux.Handle(resource.Path, requireToken(mcpHandler))
	return mux
}

// progressRelay maps the progress tokens the gateway sends to Par back to the
// client session and token of the call that is being forwarded.
type progressRelay struct {
	logger *slog.Logger
	mu     sync.Mutex
	next   uint64
	calls  map[string]progressTarget
}

type progressTarget struct {
	// ctx is the forwarded request's context. In stateless mode a notification
	// only reaches the client when sent within the request it belongs to.
	ctx     context.Context
	session *mcp.ServerSession
	token   any
}

func newProgressRelay(logger *slog.Logger) *progressRelay {
	return &progressRelay{logger: logger, calls: map[string]progressTarget{}}
}

// register returns a fresh token for Par and a function that forgets it.
func (r *progressRelay) register(t progressTarget) (string, func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.next++
	token := fmt.Sprintf("gw-%d", r.next)
	r.calls[token] = t
	return token, func() {
		r.mu.Lock()
		delete(r.calls, token)
		r.mu.Unlock()
	}
}

// deliver handles a progress notification from Par.
func (r *progressRelay) deliver(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
	token, _ := req.Params.ProgressToken.(string)
	r.mu.Lock()
	t, ok := r.calls[token]
	r.mu.Unlock()
	if !ok {
		return // the call already finished, or Par sent an unknown token
	}
	if err := t.session.NotifyProgress(t.ctx, &mcp.ProgressNotificationParams{
		ProgressToken: t.token,
		Progress:      req.Params.Progress,
		Total:         req.Params.Total,
		Message:       req.Params.Message,
	}); err != nil {
		r.logger.Warn("relaying progress", "err", err)
	}
}

// forward relays a tools/call to Par. It replaces any client-supplied identity
// in _meta with the one verified by the gateway, and swaps the client's
// progress token for one the relay can map back.
func (r *progressRelay) forward(par *mcp.ClientSession, name string) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		meta := mcp.Meta{}
		for k, v := range req.Params.Meta {
			meta[k] = v
		}
		delete(meta, MetaKey) // never trust the client for this key
		delete(meta, "progressToken")
		if ti := req.Extra.TokenInfo; ti != nil {
			scopes := ti.Scopes
			if scopes == nil {
				scopes = []string{}
			}
			meta[MetaKey] = map[string]any{"sub": ti.UserID, "scopes": scopes}
		}
		if token := req.Params.Meta["progressToken"]; token != nil {
			parToken, done := r.register(progressTarget{ctx: ctx, session: req.Session, token: token})
			defer done()
			meta["progressToken"] = parToken
		}

		var args any
		if len(req.Params.Arguments) > 0 {
			args = json.RawMessage(req.Params.Arguments)
		}
		return par.CallTool(ctx, &mcp.CallToolParams{Meta: meta, Name: name, Arguments: args})
	}
}
