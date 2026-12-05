package gateway

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseRoot(t *testing.T) {
	base := t.TempDir()
	for _, tmpl := range []string{base, filepath.Join(base, "{sub}"), filepath.Join(base, "{sub}", "home")} {
		if _, err := parseRoot("r", tmpl); err != nil {
			t.Errorf("%q: %v", tmpl, err)
		}
	}
	for _, tmpl := range []string{
		"",
		filepath.Join(base, "u-{sub}"),          // not a whole segment
		filepath.Join(base, "{sub}", "{sub}"),   // twice
		filepath.Join(base, "{user}"),           // unknown placeholder
		filepath.Join(base, "missing", "{sub}"), // base doesn't exist
		filepath.Join(base, "missing"),
	} {
		if _, err := parseRoot("r", tmpl); err == nil {
			t.Errorf("%q: want an error", tmpl)
		}
	}
	if _, err := mergeRoots("a", map[string]string{"default": "b"}); err == nil {
		t.Error("Root and Roots[default] together: want an error")
	}
}

func TestPerCallerRoot(t *testing.T) {
	base := t.TempDir()
	realBase, _ := filepath.EvalSymlinks(base)
	roots, err := parseRoots(map[string]string{
		"default": filepath.Join(base, "{sub}"),
		"home":    filepath.Join(base, "{sub}", "home"),
		"shared":  base,
	})
	if err != nil {
		t.Fatal(err)
	}

	got, err := resolveIn(roots, "", "alice", "notes.txt")
	if want := filepath.Join(realBase, "alice", "notes.txt"); err != nil || got != want {
		t.Errorf("default root: %q, %v; want %q", got, err, want)
	}
	if fi, err := os.Stat(filepath.Join(base, "alice")); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Errorf("caller's directory: %v, %v", fi, err)
	}
	got, err = resolveIn(roots, "home", "alice", "x")
	if want := filepath.Join(realBase, "alice", "home", "x"); err != nil || got != want {
		t.Errorf("home root: %q, %v; want %q", got, err, want)
	}
	got, err = resolveIn(roots, "shared", "", "team/x")
	if want := filepath.Join(realBase, "team", "x"); err != nil || got != want {
		t.Errorf("shared root without a caller: %q, %v; want %q", got, err, want)
	}

	for _, sub := range []string{"", ".", "..", "a/b", "../bob", "a\\b", "a\x00b"} {
		if got, err := resolveIn(roots, "", sub, "x"); err == nil {
			t.Errorf("caller %q: got %q, want an error", sub, got)
		}
	}
	if _, err := resolveIn(roots, "", "alice", "../bob/x"); err == nil {
		t.Error("climbing into another caller's directory: want an error")
	}
	if _, err := resolveIn(roots, "nope", "alice", "x"); err == nil || !strings.Contains(err.Error(), "default, home, shared") {
		t.Errorf("unknown root: %v", err)
	}

	// A caller's directory that is a symlink to another's is refused.
	os.MkdirAll(filepath.Join(base, "bob"), 0o700)
	os.Symlink(filepath.Join(base, "bob"), filepath.Join(base, "mallory"))
	if got, err := resolveIn(roots, "", "mallory", "x"); err == nil {
		t.Errorf("symlinked caller directory: got %q, want an error", got)
	}
	// So is a symlink further down a per-caller root.
	os.MkdirAll(filepath.Join(base, "carol"), 0o700)
	os.Symlink(filepath.Join(base, "bob"), filepath.Join(base, "carol", "home"))
	if got, err := resolveIn(roots, "home", "carol", "x"); err == nil {
		t.Errorf("symlink inside the caller's root: got %q, want an error", got)
	}
}
