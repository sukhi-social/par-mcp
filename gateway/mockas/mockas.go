// Package mockas is a minimal OAuth authorization server for local testing.
// It signs RS256 JWT access tokens and serves RFC 8414 metadata and a JWK Set.
//
// It implements only the client_credentials grant without client
// authentication. Never use it outside tests and local demos.
package mockas

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const keyID = "mock-key-1"

// Server is a mock authorization server. Issuer must be set to the URL it is served at.
type Server struct {
	Issuer string
	key    *rsa.PrivateKey
}

// New generates a fresh signing key.
func New(issuer string) (*Server, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	return &Server{Issuer: issuer, key: key}, nil
}

// Mint signs an access token for subject, audience and scopes, valid for ttl
// (negative ttl yields an already expired token).
func (s *Server) Mint(subject, audience string, scopes []string, ttl time.Duration) (string, error) {
	now := time.Now()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":   s.Issuer,
		"sub":   subject,
		"aud":   audience,
		"scope": strings.Join(scopes, " "),
		"iat":   now.Unix(),
		"exp":   now.Add(ttl).Unix(),
	})
	tok.Header["kid"] = keyID
	return tok.SignedString(s.key)
}

// Handler serves /.well-known/oauth-authorization-server, /jwks and /token.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer":                                s.Issuer,
			"jwks_uri":                              s.Issuer + "/jwks",
			"token_endpoint":                        s.Issuer + "/token",
			"grant_types_supported":                 []string{"client_credentials"},
			"token_endpoint_auth_methods_supported": []string{"none"},
		})
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, r *http.Request) {
		pub := s.key.PublicKey
		writeJSON(w, http.StatusOK, map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "use": "sig", "alg": "RS256", "kid": keyID,
			"n": b64(pub.N.Bytes()),
			"e": b64(big.NewInt(int64(pub.E)).Bytes()),
		}}})
	})
	// POST /token  grant_type=client_credentials&client_id=alice&resource=...&scope=a b
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("grant_type") != "client_credentials" || r.FormValue("client_id") == "" || r.FormValue("resource") == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
			return
		}
		tok, err := s.Mint(r.FormValue("client_id"), r.FormValue("resource"), strings.Fields(r.FormValue("scope")), time.Hour)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"access_token": tok, "token_type": "Bearer", "expires_in": 3600})
	})
	return mux
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
