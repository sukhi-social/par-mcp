// Command par-mcp-gateway serves stdio MCP servers over OAuth-protected Streamable HTTP.
//
// One server, given after "--":
//
//	par-mcp-gateway -resource https://mcp.example.com/mcp -issuer https://auth.example.com \
//	  -scopes mcp:tools -- par run --package path/to/server
//
// Several servers, from a config file (and optionally one more after "--"):
//
//	par-mcp-gateway -resource ... -issuer ... -config gateway.json
//
// where gateway.json looks like this (each server runs in the file's directory
// unless it sets "dir"):
//
//	{
//	  "name": "loka",
//	  "servers": [
//	    {"name": "flows", "command": ["par", "run", "--package", "flows"]},
//	    {"name": "hako", "command": ["hako-mcp"], "toolPrefix": "hako_"}
//	  ],
//	  "hostApi": true,
//	  "roots": {"default": "data/{sub}", "shared": "data/shared"}
//	}
//
// "hostApi" lets backends call each other's tools, resolve paths under
// "roots" and take locks through the gateway (see gateway.HostKey). A root
// with {sub} is each caller's own directory. "root": "dir" is shorthand for
// "roots": {"default": "dir"}.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"github.com/sukhi-social/par-mcp/gateway"
)

// fileConfig is the format of the -config file.
type fileConfig struct {
	Name    string            `json:"name"`
	Version string            `json:"version"`
	Servers []gateway.Backend `json:"servers"`
	// HostAPI, Root and Roots: see gateway.Config. Directories are relative
	// to the file.
	HostAPI bool              `json:"hostApi"`
	Root    string            `json:"root"`
	Roots   map[string]string `json:"roots"`
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "listen address")
	resource := flag.String("resource", "", "canonical URL of the MCP endpoint (token audience), e.g. https://mcp.example.com/mcp")
	issuer := flag.String("issuer", "", "authorization server issuer")
	jwks := flag.String("jwks", "", "JWK Set URL (default: discovered from the issuer)")
	scopes := flag.String("scopes", "", "space-separated scopes required on every request")
	configPath := flag.String("config", "", "JSON file listing the backend servers")
	hostAPI := flag.Bool("host-api", false, "let backends call other tools, resolve paths and take locks through the gateway")
	root := flag.String("root", "", "directory under which the host API resolves paths")
	flag.Parse()

	var fc fileConfig
	if *configPath != "" {
		data, err := os.ReadFile(*configPath)
		if err != nil {
			log.Fatal(err)
		}
		dec := json.NewDecoder(strings.NewReader(string(data)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&fc); err != nil {
			log.Fatalf("%s: %v", *configPath, err)
		}
		// Servers run in the config file's directory unless they say otherwise,
		// so relative paths in the file mean what they look like.
		base := filepath.Dir(*configPath)
		if fc.Root != "" && !filepath.IsAbs(fc.Root) {
			fc.Root = filepath.Join(base, fc.Root)
		}
		for name, dir := range fc.Roots {
			if !filepath.IsAbs(dir) {
				fc.Roots[name] = filepath.Join(base, dir)
			}
		}
		for i := range fc.Servers {
			if !filepath.IsAbs(fc.Servers[i].Dir) {
				fc.Servers[i].Dir = filepath.Join(base, fc.Servers[i].Dir)
			}
		}
	}
	if (len(fc.Servers) == 0 && flag.NArg() == 0) || *resource == "" || *issuer == "" {
		log.Fatal("usage: par-mcp-gateway -resource URL -issuer URL [-jwks URL] [-scopes 'a b'] [-config FILE] [-- <command...>]")
	}

	if *root != "" {
		fc.Root = *root
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	g, err := gateway.New(ctx, gateway.Config{
		Backends:   fc.Servers,
		ParCommand: flag.Args(),
		Name:       fc.Name,
		Version:    fc.Version,
		Resource:   *resource,
		Issuer:     *issuer,
		JWKSURL:    *jwks,
		Scopes:     strings.Fields(*scopes),
		HostAPI:    fc.HostAPI || *hostAPI,
		Root:       fc.Root,
		Roots:      fc.Roots,
		Logger:     logger,
	})
	if err != nil {
		log.Fatal(err)
	}
	defer g.Close()

	srv := &http.Server{Addr: *addr, Handler: g.Handler()}
	go func() { <-ctx.Done(); srv.Close() }()
	logger.Info("listening", "addr", *addr, "resource", *resource)
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		log.Fatal(err)
	}
}
