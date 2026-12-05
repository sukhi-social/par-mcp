package gateway

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// DefaultRoot is the name of the root that Config.Root sets and that
// host.resolve_path uses when no root is named.
const DefaultRoot = "default"

// subPlaceholder in a root template is replaced by the caller's subject.
const subPlaceholder = "{sub}"

// root is a parsed root template.
type root struct {
	name string
	base string // absolute; the whole directory, or the part before {sub}
	rest string // relative part after {sub}; only for per-caller roots
	// perCaller is true when the template contains {sub}.
	perCaller bool
}

// parseRoots validates root templates. Each base directory must exist.
func parseRoots(templates map[string]string) (map[string]*root, error) {
	roots := map[string]*root{}
	for name, tmpl := range templates {
		r, err := parseRoot(name, tmpl)
		if err != nil {
			return nil, err
		}
		roots[name] = r
	}
	return roots, nil
}

func parseRoot(name, tmpl string) (*root, error) {
	if name == "" || tmpl == "" {
		return nil, fmt.Errorf("gateway: root %q: name and directory are required", name)
	}
	abs, err := filepath.Abs(tmpl)
	if err != nil {
		return nil, fmt.Errorf("gateway: root %q: %w", name, err)
	}
	r := &root{name: name, base: abs}
	segments := strings.Split(abs, string(filepath.Separator))
	for i, seg := range segments {
		if !strings.Contains(seg, subPlaceholder) {
			continue
		}
		if seg != subPlaceholder || r.perCaller {
			return nil, fmt.Errorf("gateway: root %q: %s must appear once, as a whole path segment (like data/%s): %q", name, subPlaceholder, subPlaceholder, tmpl)
		}
		r.perCaller = true
		r.base = strings.Join(segments[:i], string(filepath.Separator))
		r.rest = filepath.Join(segments[i+1:]...)
	}
	if strings.ContainsAny(r.base, "{}") || strings.ContainsAny(r.rest, "{}") {
		return nil, fmt.Errorf("gateway: root %q: the only placeholder is %s: %q", name, subPlaceholder, tmpl)
	}
	if fi, err := os.Stat(r.base); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("gateway: root %q: %q is not a directory", name, r.base)
	}
	return r, nil
}

// dir is the root's directory for the caller with subject sub. A per-caller
// directory is created (mode 0700) if missing, and must be a real directory
// under the base, not a symlink to somewhere else (such as another caller's).
func (r *root) dir(sub string) (string, error) {
	if !r.perCaller {
		return r.base, nil
	}
	if sub == "" {
		return "", fmt.Errorf("root %q is per caller, and this call has no caller", r.name)
	}
	if sub == "." || sub == ".." || strings.ContainsAny(sub, "/\\\x00") {
		return "", fmt.Errorf("root %q: the caller %q can't be used as a directory name", r.name, sub)
	}
	realBase, err := filepath.EvalSymlinks(r.base)
	if err != nil {
		return "", err
	}
	callerDir := filepath.Join(realBase, sub)
	if fi, err := os.Lstat(callerDir); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("root %q: %q is a symlink", r.name, callerDir)
	}
	dir := filepath.Join(callerDir, r.rest)
	if !within(callerDir, dir) {
		return "", fmt.Errorf("root %q leaves the caller's directory", r.name)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	// Check again after creating, in case of a race, and through every level.
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	if realCaller, err := filepath.EvalSymlinks(callerDir); err != nil || realCaller != callerDir || !within(callerDir, realDir) {
		return "", fmt.Errorf("root %q: the caller's directory leads outside %q", r.name, callerDir)
	}
	return realDir, nil
}

// resolveIn resolves path p under the named root for the caller sub.
func resolveIn(roots map[string]*root, name, sub, p string) (string, error) {
	if name == "" {
		name = DefaultRoot
	}
	r, ok := roots[name]
	if !ok {
		names := make([]string, 0, len(roots))
		for n := range roots {
			names = append(names, n)
		}
		slices.Sort(names)
		return "", fmt.Errorf("unknown root %q (configured: %s)", name, strings.Join(names, ", "))
	}
	dir, err := r.dir(sub)
	if err != nil {
		return "", err
	}
	return resolveUnder(dir, p)
}

// mergeRoots combines Config.Root and Config.Roots.
func mergeRoots(single string, named map[string]string) (map[string]string, error) {
	all := map[string]string{}
	for k, v := range named {
		all[k] = v
	}
	if single != "" {
		if _, dup := all[DefaultRoot]; dup {
			return nil, errors.New("gateway: set Root or Roots[\"default\"], not both")
		}
		all[DefaultRoot] = single
	}
	return all, nil
}
