package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// HostKey is the _meta key under which a backend receives the host API for
// the call it is handling, when Config.HostAPI is on:
// {"url": "http://127.0.0.1:.../", "token": "..."}.
//
// The URL is a stateless Streamable HTTP MCP endpoint on the loopback
// interface that answers in plain JSON. With the token as a bearer token, the
// backend can call tools/call on it until the call it is handling returns:
//
//   - any tool of any backend, under the name clients see. The call is made as
//     the same caller, so the callee sees the same identity under MetaKey;
//   - host.resolve_path {"path", "root"?}: the absolute path of a relative
//     path under a root of Config.Roots ("default" if not named), refusing
//     paths that escape it (also through symlinks). A root containing {sub}
//     is the caller's own directory;
//   - host.lock {"name", "waitSeconds"?} and host.unlock {"lease"}: named
//     locks shared by all backends. host.lock waits for the lock (30 seconds
//     by default) and returns a lease. Leases still held when the call that
//     took them returns are released then.
const HostKey = "io.github.par-mcp/host"

// MaxCallDepth bounds how deeply host API calls can nest (a tool calling a
// tool calling a tool ...), so a cycle fails instead of running forever. A
// client's call is at depth 0; a call it makes through the host API at 1.
const MaxCallDepth = 8

const (
	defaultLockWait = 30 * time.Second
	maxLockWait     = 10 * time.Minute
)

// keepAliveEvery is how often a slow host API response sends a newline.
// Par's Http.Fetch gives up after 10 seconds without a byte.
var keepAliveEvery = 5 * time.Second

// host serves the host API.
type host struct {
	url    string
	roots  map[string]*root
	server *mcp.Server
	http   *http.Server

	mu     sync.Mutex
	calls  map[string]*hostCall // token -> call in progress
	locks  map[string]chan struct{}
	leases map[string]*lease
}

// hostCall is a forwarded call whose backend may use the host API.
type hostCall struct {
	info   *auth.TokenInfo // the caller, as seen by nested calls
	leases map[string]bool
}

type lease struct {
	name string
	call *hostCall
}

func newHost(g *Gateway, templates map[string]string) (*host, error) {
	roots, err := parseRoots(templates)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("gateway: host API: %w", err)
	}
	h := &host{
		url:    "http://" + ln.Addr().String() + "/",
		roots:  roots,
		calls:  map[string]*hostCall{},
		locks:  map[string]chan struct{}{},
		leases: map[string]*lease{},
	}
	h.server = mcp.NewServer(&mcp.Implementation{Name: "par-mcp-host", Version: "0.1.0"}, &mcp.ServerOptions{Logger: g.cfg.Logger})
	h.addTools()

	handler := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return h.server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, Logger: g.cfg.Logger},
	)
	requireToken := auth.RequireBearerToken(h.verify, &auth.RequireBearerTokenOptions{AllowMissingExpiration: true})
	h.http = &http.Server{Handler: requireToken(keepAlive(handler, keepAliveEvery))}
	go h.http.Serve(ln)
	return h, nil
}

func (h *host) close() error { return h.http.Close() }

// begin registers a call made by caller at the given depth and returns the
// token its backend uses for the host API, and a function to call when the
// call returns: it revokes the token and releases the call's leases.
func (h *host) begin(caller *auth.TokenInfo, depth int) (string, func()) {
	info := &auth.TokenInfo{Extra: map[string]any{"depth": depth}}
	if caller != nil {
		info.UserID = caller.UserID
		info.Scopes = caller.Scopes
	}
	token := randomID()
	call := &hostCall{info: info, leases: map[string]bool{}}
	h.mu.Lock()
	h.calls[token] = call
	h.mu.Unlock()
	return token, func() {
		h.mu.Lock()
		delete(h.calls, token)
		for id := range call.leases {
			h.releaseLocked(id)
		}
		h.mu.Unlock()
	}
}

// verify accepts the tokens of calls in progress.
func (h *host) verify(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	call, ok := h.calls[token]
	if !ok {
		return nil, fmt.Errorf("not a call in progress: %w", auth.ErrInvalidToken)
	}
	// A copy that also names the call, for host.lock.
	extra := map[string]any{"call": token}
	for k, v := range call.info.Extra {
		extra[k] = v
	}
	return &auth.TokenInfo{UserID: call.info.UserID, Scopes: call.info.Scopes, Extra: extra}, nil
}

// callDepth is how deep a call made with ti is nested: 0 for a client's call.
func callDepth(ti *auth.TokenInfo) int {
	if ti == nil {
		return 0
	}
	d, _ := ti.Extra["depth"].(int)
	return d
}

func (h *host) addTools() {
	if len(h.roots) > 0 {
		names := make([]string, 0, len(h.roots))
		for n := range h.roots {
			names = append(names, n)
		}
		slices.Sort(names)
		mcp.AddTool(h.server, &mcp.Tool{
			Name: "host.resolve_path",
			Description: "Resolves a relative path under one of the gateway's root directories to an absolute path. " +
				"Fails if the path would leave the root. Roots: " + strings.Join(names, ", ") + ` (default: "default").`,
		}, func(_ context.Context, req *mcp.CallToolRequest, in struct {
			Path string `json:"path"`
			Root string `json:"root,omitempty"`
		}) (*mcp.CallToolResult, any, error) {
			p, err := resolveIn(h.roots, in.Root, req.Extra.TokenInfo.UserID, in.Path)
			if err != nil {
				return errorResult(err.Error()), nil, nil
			}
			return textResult(p), nil, nil
		})
	}
	mcp.AddTool(h.server, &mcp.Tool{
		Name:        "host.lock",
		Description: "Takes a named lock, waiting for it if needed, and returns a lease. The lease is released by host.unlock or when the calling tool call returns.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Name        string  `json:"name"`
		WaitSeconds float64 `json:"waitSeconds,omitempty"`
	}) (*mcp.CallToolResult, any, error) {
		if in.Name == "" {
			return errorResult("name is required"), nil, nil
		}
		wait := defaultLockWait
		if in.WaitSeconds > 0 {
			wait = min(time.Duration(in.WaitSeconds*float64(time.Second)), maxLockWait)
		}
		token, _ := req.Extra.TokenInfo.Extra["call"].(string)
		id, err := h.lock(ctx, token, in.Name, wait)
		if err != nil {
			return errorResult(err.Error()), nil, nil
		}
		return textResult(id), nil, nil
	})
	mcp.AddTool(h.server, &mcp.Tool{
		Name:        "host.unlock",
		Description: "Releases a lease returned by host.lock.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in struct {
		Lease string `json:"lease"`
	}) (*mcp.CallToolResult, any, error) {
		h.mu.Lock()
		ok := h.releaseLocked(in.Lease)
		h.mu.Unlock()
		if !ok {
			return errorResult("unknown lease (already released?)"), nil, nil
		}
		return textResult("released"), nil, nil
	})
}

// lock takes the named lock for the call with the given token.
func (h *host) lock(ctx context.Context, token, name string, wait time.Duration) (string, error) {
	h.mu.Lock()
	ch, ok := h.locks[name]
	if !ok {
		ch = make(chan struct{}, 1)
		h.locks[name] = ch
	}
	h.mu.Unlock()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case ch <- struct{}{}:
	case <-timer.C:
		return "", fmt.Errorf("lock %q is still held after %s", name, wait)
	case <-ctx.Done():
		return "", ctx.Err()
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	call, ok := h.calls[token]
	if !ok { // the call returned while we waited
		<-ch
		return "", errors.New("the calling tool call already returned")
	}
	id := "lease-" + randomID()
	h.leases[id] = &lease{name: name, call: call}
	call.leases[id] = true
	return id, nil
}

// releaseLocked releases a lease. h.mu must be held.
func (h *host) releaseLocked(id string) bool {
	l, ok := h.leases[id]
	if !ok {
		return false
	}
	delete(h.leases, id)
	delete(l.call.leases, id)
	<-h.locks[l.name]
	return true
}

// resolveUnder returns the absolute path of the relative path p under root,
// or an error if it would leave root, lexically or through a symlink. Parts
// of the path that don't exist yet are allowed, so it can name a file to
// create. Nothing stops a symlink from being created after the check.
func resolveUnder(root, p string) (string, error) {
	if p == "" {
		return "", errors.New("path is required")
	}
	if filepath.IsAbs(p) {
		return "", fmt.Errorf("path %q must be relative", p)
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	joined := filepath.Join(realRoot, p)
	if !within(realRoot, joined) {
		return "", fmt.Errorf("path %q leaves the root", p)
	}
	// Resolve symlinks in the longest prefix that exists.
	existing, rest := joined, ""
	for {
		if _, err := os.Lstat(existing); err == nil {
			break
		}
		rest = filepath.Join(filepath.Base(existing), rest)
		existing = filepath.Dir(existing)
	}
	real, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return "", err
	}
	final := filepath.Join(real, rest)
	if !within(realRoot, final) {
		return "", fmt.Errorf("path %q leaves the root through a symlink", p)
	}
	return final, nil
}

func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

func randomID() string {
	b := make([]byte, 24)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// keepAlive answers normally if next finishes within every. Otherwise it
// commits to 200 with a JSON body and sends a newline every interval until
// next finishes, then sends next's body. Leading whitespace is valid JSON, so
// clients that read the whole body still parse it, and clients with a read
// timeout (like Par's 10 seconds) don't give up on long tool calls. The
// status code of a slow response is always 200; the JSON-RPC body still
// carries any error.
func keepAlive(next http.Handler, every time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := &bufferedResponse{header: http.Header{}}
		done := make(chan struct{})
		go func() {
			defer close(done)
			next.ServeHTTP(buf, r)
		}()
		timer := time.NewTimer(every)
		defer timer.Stop()
		select {
		case <-done:
			for k, v := range buf.header {
				w.Header()[k] = v
			}
			w.WriteHeader(buf.statusCode())
			w.Write(buf.body.Bytes())
			return
		case <-timer.C:
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-done:
				w.Write(buf.body.Bytes())
				return
			case <-ticker.C:
				w.Write([]byte("\n"))
			}
		}
	})
}

// bufferedResponse collects a response so keepAlive can decide how to send it.
type bufferedResponse struct {
	mu     sync.Mutex
	header http.Header
	code   int
	body   bytes.Buffer
}

func (b *bufferedResponse) Header() http.Header { return b.header }
func (b *bufferedResponse) Flush()              {}

func (b *bufferedResponse) WriteHeader(code int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.code == 0 {
		b.code = code
	}
}

func (b *bufferedResponse) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.code == 0 {
		b.code = http.StatusOK
	}
	return b.body.Write(p)
}

func (b *bufferedResponse) statusCode() int {
	if b.code == 0 {
		return http.StatusOK
	}
	return b.code
}
