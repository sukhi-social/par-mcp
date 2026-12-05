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
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"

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
	// HostAPI lets backends call back into the gateway while they handle a
	// call: to call any other backend's tool (as the same caller), to resolve
	// paths under Roots, and to take named locks. Each forwarded call carries a
	// loopback URL and a token valid only until that call returns, in _meta
	// under HostKey.
	HostAPI bool
	// Roots are the directories that the host API's host.resolve_path
	// resolves relative paths under, by name. A directory may contain {sub}
	// as a whole path segment, e.g. "data/{sub}": each caller then gets its
	// own directory, named after its subject and created on first use, and
	// can't reach another caller's through that root. The part before {sub}
	// must exist. With no roots, host.resolve_path is disabled.
	Roots map[string]string
	// Root is shorthand for Roots["default"], the root used when none is named.
	Root string
	// HTTPClient is used for discovery and JWKS fetches. Defaults to http.DefaultClient.
	HTTPClient *http.Client
	Logger     *slog.Logger
}

// Gateway is a running gateway.
type Gateway struct {
	cfg     Config
	name    string
	client  *mcp.Client
	relay   *progressRelay
	server  *mcp.Server
	host    *host // nil unless Config.HostAPI
	handler http.Handler

	// life is cancelled by Close; it bounds restarts.
	life     context.Context
	stop     context.CancelFunc
	closing  atomic.Bool
	watchers sync.WaitGroup

	mu       sync.Mutex // guards backends' tool registrations and owner
	backends []*backend
	owner    map[string]*backend // client-visible tool name -> backend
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

	g := &Gateway{cfg: cfg, owner: map[string]*backend{}}
	g.life, g.stop = context.WithCancel(context.WithoutCancel(ctx))
	if cfg.HostAPI {
		roots, err := mergeRoots(cfg.Root, cfg.Roots)
		if err != nil {
			return nil, err
		}
		h, err := newHost(g, roots)
		if err != nil {
			return nil, err
		}
		g.host = h
	}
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

// Handler serves /mcp and the protected resource metadata.
func (g *Gateway) Handler() http.Handler { return g.handler }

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
