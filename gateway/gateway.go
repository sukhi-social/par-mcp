// Package gateway fronts stdio MCP servers (one written in Par, and any others
// such as runners in Rust, Ruby or Racket) with a single OAuth-protected
// Streamable HTTP endpoint, using the official Go SDK.
//
// The gateway starts each backend as a child process, mirrors their tools as
// one combined list, and forwards every tools/call over stdio to the backend
// that owns the tool. It acts as an OAuth 2.1 resource server:
// it serves RFC 9728 protected resource metadata, rejects requests without a
// valid bearer token (401 + WWW-Authenticate), and verifies JWT access tokens
// against the authorization server's JWKS, including the audience (RFC 8707).
// Config.Verifier replaces JWT verification, e.g. for opaque tokens.
//
// The caller's identity is passed to backends in the request's _meta under MetaKey.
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

// Backend is one stdio MCP server behind the gateway.
type Backend struct {
	// Name labels the backend in logs and errors, e.g. "flows" or "hako".
	Name string `json:"name"`
	// Command starts the server, e.g. {"par", "run", "--package", "flows"}.
	Command []string `json:"command"`
	// Dir is the working directory for Command. Empty means the gateway's.
	Dir string `json:"dir,omitempty"`
	// ToolPrefix is prepended to the backend's tool names as clients see them,
	// e.g. "hako_" turns "run" into "hako_run". Calls are forwarded under the
	// original name.
	ToolPrefix string `json:"toolPrefix,omitempty"`
}

// Config configures a Gateway.
type Config struct {
	// Backends are the stdio MCP servers to front. Tool names must be unique
	// across backends (use ToolPrefix to make them so).
	Backends []Backend
	// ParCommand is shorthand for a single backend named "par".
	ParCommand []string
	// Name and Version identify the gateway to clients. Empty means the first
	// backend's.
	Name, Version string
	// Resource is the canonical URL of the MCP endpoint, e.g. "https://mcp.example.com/mcp".
	// Access tokens must carry it in their "aud" claim.
	Resource string
	// Issuer is the authorization server's issuer identifier. It is advertised
	// in the protected resource metadata so clients can find the authorization
	// server. Required unless Verifier is set.
	Issuer string
	// JWKSURL is the authorization server's JWK Set. If empty, it is discovered
	// from the issuer's metadata (RFC 8414 / OpenID Connect Discovery).
	// Ignored when Verifier is set.
	JWKSURL string
	// Verifier, if set, replaces the built-in JWT verification, e.g. to accept
	// opaque tokens checked by token introspection (RFC 7662) or a database
	// lookup. It must reject tokens not issued for Resource, and should return
	// an error wrapping auth.ErrInvalidToken for bad tokens (other errors become
	// 500). The returned TokenInfo's UserID and Scopes are passed to backends
	// under MetaKey, and Scopes is checked against Scopes. No JWKS is fetched.
	Verifier auth.TokenVerifier
	// AllowMissingExpiration accepts tokens whose TokenInfo has no Expiration.
	// By default such tokens are rejected. Only useful with Verifier, for
	// tokens whose lifetime is checked by the verifier itself.
	AllowMissingExpiration bool
	// Scopes are required on every request. ScopesSupported is advertised in the metadata.
	Scopes          []string
	ScopesSupported []string
	// HTTPClient is used for discovery and JWKS fetches. Defaults to http.DefaultClient.
	HTTPClient *http.Client
	Logger     *slog.Logger
}

// Gateway is a running gateway.
type Gateway struct {
	cfg      Config
	name     string
	sessions []*mcp.ClientSession
	server   *mcp.Server
	handler  http.Handler
}

// New starts every backend, mirrors their tools and builds the HTTP handler.
// Cancelling ctx stops background JWKS refreshes; call Close to stop the backends.
func New(ctx context.Context, cfg Config) (*Gateway, error) {
	if len(cfg.ParCommand) > 0 {
		cfg.Backends = append(cfg.Backends, Backend{Name: "par", Command: cfg.ParCommand})
	}
	if len(cfg.Backends) == 0 || cfg.Resource == "" {
		return nil, errors.New("gateway: at least one backend and Resource are required")
	}
	if cfg.Verifier == nil && cfg.Issuer == "" {
		return nil, errors.New("gateway: Issuer is required unless Verifier is set")
	}
	for i, b := range cfg.Backends {
		if len(b.Command) == 0 {
			return nil, fmt.Errorf("gateway: backend %d (%q) has no command", i, b.Name)
		}
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = http.DefaultClient
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	verify := cfg.Verifier
	if verify == nil {
		var err error
		if verify, err = jwtVerifier(ctx, &cfg); err != nil {
			return nil, err
		}
	}

	g := &Gateway{cfg: cfg}
	if err := g.start(ctx); err != nil {
		g.Close()
		return nil, err
	}
	g.handler = g.buildHandler(verify)
	return g, nil
}

// jwtVerifier builds the default verifier: JWTs signed by the issuer's keys,
// discovering the JWKS URL from the issuer's metadata if it is not set.
func jwtVerifier(ctx context.Context, cfg *Config) (auth.TokenVerifier, error) {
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
	return verifier.Verify, nil
}

// start connects to every backend and registers their tools on one server.
func (g *Gateway) start(ctx context.Context) error {
	cfg := g.cfg
	relay := newProgressRelay(cfg.Logger)
	client := mcp.NewClient(&mcp.Implementation{Name: "par-mcp-gateway", Version: "0.1.0"}, &mcp.ClientOptions{
		ProgressNotificationHandler: relay.deliver,
	})

	type mirrored struct {
		tool    *mcp.Tool
		handler mcp.ToolHandler
	}
	var tools []mirrored
	owner := map[string]string{} // client-visible tool name -> backend name
	var instructions []string
	var first *mcp.InitializeResult

	for _, b := range cfg.Backends {
		cmd := exec.Command(b.Command[0], b.Command[1:]...)
		cmd.Dir = b.Dir
		cs, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
		if err != nil {
			return fmt.Errorf("gateway: starting backend %q: %w", b.Name, err)
		}
		g.sessions = append(g.sessions, cs)

		info := cs.InitializeResult()
		if first == nil {
			first = info
		}
		if info.Instructions != "" {
			instructions = append(instructions, info.Instructions)
		}
		for tool, err := range cs.Tools(ctx, nil) {
			if err != nil {
				return fmt.Errorf("gateway: listing tools of backend %q: %w", b.Name, err)
			}
			original := tool.Name
			visible := *tool
			visible.Name = b.ToolPrefix + original
			if other, dup := owner[visible.Name]; dup {
				return fmt.Errorf("gateway: tool %q is provided by both %q and %q; set toolPrefix on one of them", visible.Name, other, b.Name)
			}
			owner[visible.Name] = b.Name
			tools = append(tools, mirrored{&visible, relay.forward(cs, original)})
			cfg.Logger.Info("mirrored tool", "name", visible.Name, "backend", b.Name)
		}
	}

	name, version := cfg.Name, cfg.Version
	if name == "" {
		name = first.ServerInfo.Name
	}
	if version == "" {
		version = first.ServerInfo.Version
	}
	g.name = name
	g.server = mcp.NewServer(&mcp.Implementation{Name: name, Version: version}, &mcp.ServerOptions{
		Instructions: strings.Join(instructions, "\n\n"),
		Logger:       cfg.Logger,
	})
	for _, t := range tools {
		g.server.AddTool(t.tool, t.handler)
	}
	return nil
}

// Handler serves /mcp and the protected resource metadata.
func (g *Gateway) Handler() http.Handler { return g.handler }

// Close stops every backend, in parallel: each gets its stdin closed and a
// few seconds to exit before the SDK terminates it.
func (g *Gateway) Close() error {
	errs := make([]error, len(g.sessions))
	var wg sync.WaitGroup
	for i, cs := range g.sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = cs.Close()
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (g *Gateway) buildHandler(verify auth.TokenVerifier) http.Handler {
	resource, _ := url.Parse(g.cfg.Resource)
	metadataPath := "/.well-known/oauth-protected-resource" + strings.TrimSuffix(resource.Path, "/")
	metadataURL := (&url.URL{Scheme: resource.Scheme, Host: resource.Host, Path: metadataPath}).String()

	scopes := g.cfg.ScopesSupported
	if len(scopes) == 0 {
		scopes = g.cfg.Scopes
	}
	var authServers []string
	if g.cfg.Issuer != "" {
		authServers = []string{g.cfg.Issuer}
	}
	metadata := auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource:               g.cfg.Resource,
		AuthorizationServers:   authServers,
		ScopesSupported:        scopes,
		BearerMethodsSupported: []string{"header"},
		ResourceName:           g.name,
	})

	mcpHandler := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return g.server },
		&mcp.StreamableHTTPOptions{Stateless: true, Logger: g.cfg.Logger},
	)
	requireToken := auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{
		ResourceMetadataURL:    metadataURL,
		Scopes:                 g.cfg.Scopes,
		AllowMissingExpiration: g.cfg.AllowMissingExpiration,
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

// forward relays a tools/call to a backend. It replaces any client-supplied identity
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
