package gateway

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/MicahParks/keyfunc/v3"
	"github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/auth"
)

// JWTVerifier verifies JWT access tokens against a JWK Set.
type JWTVerifier struct {
	keys     keyfunc.Keyfunc
	issuer   string
	audience string
}

// NewJWTVerifier fetches the JWK Set at jwksURL (refreshing it in the
// background until ctx ends) and verifies tokens issued by issuer for audience.
func NewJWTVerifier(ctx context.Context, jwksURL, issuer, audience string) (*JWTVerifier, error) {
	keys, err := keyfunc.NewDefaultCtx(ctx, []string{jwksURL})
	if err != nil {
		return nil, fmt.Errorf("gateway: loading JWKS %s: %w", jwksURL, err)
	}
	return &JWTVerifier{keys: keys, issuer: issuer, audience: audience}, nil
}

// Verify implements auth.TokenVerifier.
func (v *JWTVerifier) Verify(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	claims := jwt.MapClaims{}
	_, err := jwt.ParseWithClaims(token, claims, v.keys.Keyfunc,
		jwt.WithValidMethods([]string{"RS256", "RS384", "RS512", "ES256", "ES384", "PS256"}),
		jwt.WithIssuer(v.issuer),
		jwt.WithAudience(v.audience),
		jwt.WithExpirationRequired(),
	)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", auth.ErrInvalidToken, err)
	}
	exp, _ := claims.GetExpirationTime()
	sub, _ := claims.GetSubject()
	return &auth.TokenInfo{
		Scopes:     scopesOf(claims),
		Expiration: exp.Time,
		UserID:     sub,
	}, nil
}

// scopesOf reads "scope" (space-separated, RFC 9068) or "scp" (array or string).
func scopesOf(claims jwt.MapClaims) []string {
	if s, ok := claims["scope"].(string); ok {
		return strings.Fields(s)
	}
	switch s := claims["scp"].(type) {
	case string:
		return strings.Fields(s)
	case []any:
		out := make([]string, 0, len(s))
		for _, x := range s {
			if str, ok := x.(string); ok {
				out = append(out, str)
			}
		}
		return out
	}
	return nil
}
