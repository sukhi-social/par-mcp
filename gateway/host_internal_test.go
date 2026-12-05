package gateway

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
)

func TestResolveUnder(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	os.MkdirAll(filepath.Join(root, "a"), 0o755)
	os.Symlink(outside, filepath.Join(root, "out"))
	os.Symlink(filepath.Join(root, "a"), filepath.Join(root, "in"))
	realRoot, _ := filepath.EvalSymlinks(root)

	ok := map[string]string{
		"x.txt":       filepath.Join(realRoot, "x.txt"),
		"a/b/new.txt": filepath.Join(realRoot, "a/b/new.txt"),
		"a/../y":      filepath.Join(realRoot, "y"),
		"in/z":        filepath.Join(realRoot, "a/z"), // a symlink that stays inside
		"./a":         filepath.Join(realRoot, "a"),
	}
	for p, want := range ok {
		if got, err := resolveUnder(root, p); err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", p, got, err, want)
		}
	}
	for _, p := range []string{"", "/etc/passwd", "..", "../x", "a/../../x", "out", "out/secret", "out/new/file"} {
		if got, err := resolveUnder(root, p); err == nil {
			t.Errorf("%q: got %q, want an error", p, got)
		}
	}
}

func testHost(t *testing.T) *host {
	t.Helper()
	g := &Gateway{cfg: Config{Logger: discard()}}
	h, err := newHost(g, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.close() })
	return h
}

// Tokens stop working, and leases are released, when the call returns.
func TestHostCallLifetime(t *testing.T) {
	h := testHost(t)
	ctx := context.Background()
	token, done := h.begin(&auth.TokenInfo{UserID: "alice", Scopes: []string{"s"}}, 1)
	ti, err := h.verify(ctx, token, nil)
	if err != nil || ti.UserID != "alice" || callDepth(ti) != 1 {
		t.Fatalf("verify = %+v, %v", ti, err)
	}
	if _, err := h.lock(ctx, token, "state", time.Second); err != nil {
		t.Fatal(err)
	}

	other, otherDone := h.begin(nil, 1)
	defer otherDone()
	if _, err := h.lock(ctx, other, "state", 50*time.Millisecond); err == nil {
		t.Fatal("a held lock was taken again")
	}

	done()
	if _, err := h.verify(ctx, token, nil); !errors.Is(err, auth.ErrInvalidToken) {
		t.Errorf("verify after the call returned: %v", err)
	}
	lease, err := h.lock(ctx, other, "state", time.Second)
	if err != nil {
		t.Fatalf("lock was not released when its call returned: %v", err)
	}
	h.mu.Lock()
	released := h.releaseLocked(lease)
	again := h.releaseLocked(lease)
	h.mu.Unlock()
	if !released || again {
		t.Errorf("release = %v, second release = %v", released, again)
	}
}

// A lock acquired for a call that returned while waiting is given back.
func TestHostLockAfterCallReturned(t *testing.T) {
	h := testHost(t)
	ctx := context.Background()
	holder, holderDone := h.begin(nil, 1)
	lease, _ := h.lock(ctx, holder, "x", time.Second)

	waiter, waiterDone := h.begin(nil, 1)
	errc := make(chan error)
	go func() {
		_, err := h.lock(ctx, waiter, "x", 5*time.Second)
		errc <- err
	}()
	time.Sleep(50 * time.Millisecond)
	waiterDone()
	h.mu.Lock()
	h.releaseLocked(lease)
	h.mu.Unlock()
	if err := <-errc; err == nil {
		t.Fatal("lock granted to a call that already returned")
	}
	holderDone()
	if _, err := h.lock(ctx, holder, "x", 100*time.Millisecond); err == nil {
		t.Fatal("holder's token should be revoked")
	}
	fresh, freshDone := h.begin(nil, 1)
	defer freshDone()
	if _, err := h.lock(ctx, fresh, "x", 100*time.Millisecond); err != nil {
		t.Fatalf("lock left held: %v", err)
	}
}

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }
