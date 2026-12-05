package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Restart backoff: the first restart waits minBackoff; a backend that dies
// again within stableAfter waits twice as long as last time, up to maxBackoff.
var (
	minBackoff  = 100 * time.Millisecond
	maxBackoff  = 30 * time.Second
	stableAfter = 10 * time.Second
)

// backend is a running Backend. Its session is replaced when it restarts.
type backend struct {
	Backend
	mu    sync.Mutex
	cs    *mcp.ClientSession // nil while restarting
	tools []string           // client-visible names registered for it
}

func (b *backend) session() *mcp.ClientSession {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cs
}

// start connects to every backend and registers their tools on one server.
// A duplicate tool name is an error here; after a restart it is only logged.
func (g *Gateway) start(ctx context.Context) error {
	cfg := g.cfg
	g.relay = newProgressRelay(cfg.Logger)
	g.client = mcp.NewClient(&mcp.Implementation{Name: "par-mcp-gateway", Version: "0.1.0"}, &mcp.ClientOptions{
		ProgressNotificationHandler: g.relay.deliver,
	})

	type started struct {
		b     *backend
		tools []*mcp.Tool
	}
	var all []started
	var instructions []string
	var first *mcp.InitializeResult
	for _, spec := range cfg.Backends {
		b := &backend{Backend: spec}
		cs, tools, err := g.connect(ctx, b)
		if err != nil {
			return err
		}
		b.cs = cs
		g.backends = append(g.backends, b)
		all = append(all, started{b, tools})

		info := cs.InitializeResult()
		if first == nil {
			first = info
		}
		if info.Instructions != "" {
			instructions = append(instructions, info.Instructions)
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
	for _, s := range all {
		if err := g.syncTools(s.b, s.tools, true); err != nil {
			return err
		}
	}
	for _, b := range g.backends {
		g.watchers.Add(1)
		go g.supervise(b)
	}
	return nil
}

// connect starts a backend process and lists its tools.
func (g *Gateway) connect(ctx context.Context, b *backend) (*mcp.ClientSession, []*mcp.Tool, error) {
	cmd := exec.Command(b.Command[0], b.Command[1:]...)
	cmd.Dir = b.Dir
	cs, err := g.client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("gateway: starting backend %q: %w", b.Name, err)
	}
	var tools []*mcp.Tool
	for tool, err := range cs.Tools(ctx, nil) {
		if err != nil {
			cs.Close()
			return nil, nil, fmt.Errorf("gateway: listing tools of backend %q: %w", b.Name, err)
		}
		tools = append(tools, tool)
	}
	return cs, tools, nil
}

// syncTools makes the registered tools of b match tools: new ones are added,
// changed ones replaced and vanished ones removed, on the client-facing server
// and on the host API. A name already owned by another backend is an error if
// strict, and skipped otherwise.
func (g *Gateway) syncTools(b *backend, tools []*mcp.Tool, strict bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	var names []string
	for _, tool := range tools {
		visible := *tool
		visible.Name = b.ToolPrefix + tool.Name
		if g.host != nil && strings.HasPrefix(visible.Name, "host.") {
			if strict {
				return fmt.Errorf("gateway: tool %q of backend %q uses the reserved prefix \"host.\"", visible.Name, b.Name)
			}
			g.cfg.Logger.Warn("skipping tool with the reserved prefix host.", "name", visible.Name, "backend", b.Name)
			continue
		}
		if other, ok := g.owner[visible.Name]; ok && other != b {
			if strict {
				return fmt.Errorf("gateway: tool %q is provided by both %q and %q; set toolPrefix on one of them", visible.Name, other.Name, b.Name)
			}
			g.cfg.Logger.Warn("skipping tool already provided by another backend", "name", visible.Name, "backend", b.Name, "owner", other.Name)
			continue
		}
		handler := g.forward(b, tool.Name)
		g.server.AddTool(&visible, handler)
		if g.host != nil {
			g.host.server.AddTool(&visible, handler)
		}
		g.owner[visible.Name] = b
		names = append(names, visible.Name)
		g.cfg.Logger.Info("mirrored tool", "name", visible.Name, "backend", b.Name)
	}
	for _, old := range b.tools {
		if !slices.Contains(names, old) {
			g.server.RemoveTools(old)
			if g.host != nil {
				g.host.server.RemoveTools(old)
			}
			delete(g.owner, old)
			g.cfg.Logger.Info("removed tool", "name", old, "backend", b.Name)
		}
	}
	b.tools = names
	return nil
}

// supervise restarts b whenever its process exits, until the gateway closes.
// Calls to b's tools fail fast while it is down.
func (g *Gateway) supervise(b *backend) {
	defer g.watchers.Done()
	delay := minBackoff
	for {
		cs := b.session()
		since := time.Now()
		err := cs.Wait()
		if g.closing.Load() {
			return
		}
		b.mu.Lock()
		b.cs = nil
		b.mu.Unlock()
		if time.Since(since) >= stableAfter {
			delay = minBackoff
		}
		g.cfg.Logger.Warn("backend exited; restarting", "backend", b.Name, "err", err, "in", delay)

		for {
			select {
			case <-g.life.Done():
				return
			case <-time.After(delay):
			}
			delay = min(delay*2, maxBackoff)
			cs, tools, err := g.connect(g.life, b)
			if err != nil {
				g.cfg.Logger.Error("restarting backend", "backend", b.Name, "err", err, "retry in", delay)
				continue
			}
			b.mu.Lock()
			if g.closing.Load() { // Close ran meanwhile and won't see this session
				b.mu.Unlock()
				cs.Close()
				return
			}
			b.cs = cs
			b.mu.Unlock()
			g.syncTools(b, tools, false)
			g.cfg.Logger.Info("backend restarted", "backend", b.Name)
			break
		}
	}
}

// Close stops every backend, in parallel: calls in flight are cancelled, and
// each backend gets its stdin closed and a few seconds to exit before the SDK
// terminates it. It also stops restarts and the host API.
func (g *Gateway) Close() error {
	g.closing.Store(true)
	if g.stop != nil {
		g.stop()
	}
	var sessions []*mcp.ClientSession
	for _, b := range g.backends {
		b.mu.Lock()
		if b.cs != nil {
			sessions = append(sessions, b.cs)
		}
		b.mu.Unlock()
	}
	errs := make([]error, len(sessions)+1)
	var wg sync.WaitGroup
	for i, cs := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = cs.Close()
		}()
	}
	wg.Wait()
	g.watchers.Wait()
	if g.host != nil {
		errs[len(sessions)] = g.host.close()
	}
	return errors.Join(errs...)
}

// forward relays a tools/call to a backend. It replaces any client-supplied
// identity in _meta with the one verified by the gateway, swaps the client's
// progress token for one the relay can map back, and, with the host API on,
// hands the backend a token for calling back during this call.
func (g *Gateway) forward(b *backend, name string) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		cs := b.session()
		if cs == nil {
			return errorResult(fmt.Sprintf("backend %q is restarting; try again shortly", b.Name)), nil
		}
		// Close cancels calls in flight; the SDK's session Close waits for them.
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		defer context.AfterFunc(g.life, cancel)()
		meta := mcp.Meta{}
		for k, v := range req.Params.Meta {
			meta[k] = v
		}
		// Never trust the client for these keys.
		delete(meta, MetaKey)
		delete(meta, HostKey)
		delete(meta, "progressToken")
		ti := req.Extra.TokenInfo
		if ti != nil {
			scopes := ti.Scopes
			if scopes == nil {
				scopes = []string{}
			}
			meta[MetaKey] = map[string]any{"sub": ti.UserID, "scopes": scopes}
		}
		if token := req.Params.Meta["progressToken"]; token != nil {
			parToken, done := g.relay.register(progressTarget{ctx: ctx, session: req.Session, token: token})
			defer done()
			meta["progressToken"] = parToken
		}
		if g.host != nil {
			depth := callDepth(ti) // 0 for a client's call
			if depth > MaxCallDepth {
				return errorResult(fmt.Sprintf("host calls nested more than %d deep", MaxCallDepth)), nil
			}
			token, done := g.host.begin(ti, depth+1)
			defer done()
			meta[HostKey] = map[string]any{"url": g.host.url, "token": token}
		}

		var args any
		if len(req.Params.Arguments) > 0 {
			args = json.RawMessage(req.Params.Arguments)
		}
		return cs.CallTool(ctx, &mcp.CallToolParams{Meta: meta, Name: name, Arguments: args})
	}
}

func errorResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}
