// Command mockas runs the mock authorization server for local demos.
package main

import (
	"flag"
	"log"
	"net/http"

	"github.com/sukhi-social/par-mcp/gateway/mockas"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:9000", "listen address")
	flag.Parse()
	s, err := mockas.New("http://" + *addr)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("mock authorization server (TEST ONLY) at %s", s.Issuer)
	log.Fatal(http.ListenAndServe(*addr, s.Handler()))
}
