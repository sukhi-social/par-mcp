// Command par-mcp-gateway serves a Par stdio MCP server over OAuth-protected Streamable HTTP.
//
//	par-mcp-gateway -addr 127.0.0.1:8080 -resource http://127.0.0.1:8080/mcp \
//	  -issuer https://auth.example.com -scopes mcp:tools -- par run --package path/to/server
package main

import (
	"context"
	"flag"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"

	"github.com/sukhi-social/par-mcp/gateway"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "listen address")
	resource := flag.String("resource", "", "canonical URL of the MCP endpoint (token audience), e.g. https://mcp.example.com/mcp")
	issuer := flag.String("issuer", "", "authorization server issuer")
	jwks := flag.String("jwks", "", "JWK Set URL (default: discovered from the issuer)")
	scopes := flag.String("scopes", "", "space-separated scopes required on every request")
	flag.Parse()
	if flag.NArg() == 0 || *resource == "" || *issuer == "" {
		log.Fatal("usage: par-mcp-gateway -resource URL -issuer URL [-jwks URL] [-scopes 'a b'] -- <par command...>")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	g, err := gateway.New(ctx, gateway.Config{
		ParCommand: flag.Args(),
		Resource:   *resource,
		Issuer:     *issuer,
		JWKSURL:    *jwks,
		Scopes:     strings.Fields(*scopes),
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
