package channel

import (
	"encoding/json"
	"time"

	"github.com/altlimit/altengine/cli/internal/common"
)

// Claims is the subscriber-token payload.
type Claims struct {
	Typ      string   `json:"typ,omitempty"`
	Iss      string   `json:"iss"`
	Channels []string `json:"channels"`
	Exp      int64    `json:"exp"` // unix seconds
	Pub      string   `json:"pub,omitempty"`
	Pid      string   `json:"pid,omitempty"`
	// Minted for an END USER (from an identity token): the issuing auth instance, the user
	// and the credential epoch, so the socket is refused once that account is disabled,
	// deleted or reset. `sub` is also what one user's sockets per channel are capped by. All
	// three are absent on org-key tokens.
	Aui string `json:"aui,omitempty"`
	Sub string `json:"sub,omitempty"`
	Ce  *int64 `json:"ce,omitempty"`
}

// SignJWT produces an HS256 token.
func SignJWT(c Claims, secret string) string {
	payload, _ := json.Marshal(c)
	return common.SignJWTPayload(payload, secret)
}

// PeekClaims decodes the payload WITHOUT verifying (to find the instance).
func PeekClaims(token string) *Claims {
	raw := common.PeekJWTPayload(token)
	if raw == nil {
		return nil
	}
	var c Claims
	if json.Unmarshal(raw, &c) != nil {
		return nil
	}
	return &c
}

// VerifyJWT checks the signature and expiry, returning the claims or nil.
func VerifyJWT(token, secret string) *Claims {
	raw := common.VerifyJWTPayload(token, secret)
	if raw == nil {
		return nil
	}
	var c Claims
	if json.Unmarshal(raw, &c) != nil || c.Typ == "stream" || len(c.Channels) == 0 {
		return nil
	}
	if c.Exp != 0 && c.Exp*1000 <= time.Now().UnixMilli() {
		return nil
	}
	return &c
}

// StreamClaims is the binary stream relay token payload.
type StreamClaims struct {
	Typ      string `json:"typ"`
	Iss      string `json:"iss"`
	Sid      string `json:"sid"`
	Role     string `json:"role"`
	Exp      int64  `json:"exp"` // unix seconds
	MaxPeers int    `json:"max_peers"`
	MaxBytes *int64 `json:"max_bytes,omitempty"`
}

// SignStreamJWT produces an HS256 stream token.
func SignStreamJWT(c StreamClaims, secret string) string {
	payload, _ := json.Marshal(c)
	return common.SignJWTPayload(payload, secret)
}

// PeekStreamClaims decodes a stream token's payload WITHOUT verifying (to find the instance).
func PeekStreamClaims(token string) *StreamClaims {
	raw := common.PeekJWTPayload(token)
	if raw == nil {
		return nil
	}
	var c StreamClaims
	if json.Unmarshal(raw, &c) != nil {
		return nil
	}
	return &c
}

// VerifyStreamJWT checks the signature, expiry, and claim shape of a stream token.
// Strictly isolated from subscriber tokens (requires typ=="stream", sid, role, max_peers).
func VerifyStreamJWT(token, secret string) *StreamClaims {
	raw := common.VerifyJWTPayload(token, secret)
	if raw == nil {
		return nil
	}
	var c StreamClaims
	if json.Unmarshal(raw, &c) != nil {
		return nil
	}
	if c.Typ != "stream" || c.Iss == "" || c.Sid == "" {
		return nil
	}
	if c.Role != "host" && c.Role != "peer" {
		return nil
	}
	if c.MaxPeers < 2 || c.MaxPeers > maxStreamPeers {
		return nil
	}
	if c.MaxBytes != nil && *c.MaxBytes <= 0 {
		return nil
	}
	if c.Exp <= 0 || c.Exp*1000 <= time.Now().UnixMilli() {
		return nil
	}
	return &c
}

// LooksLikeJWT reports whether a bearer token is a JWT (3 dot-parts) vs an API key.
func LooksLikeJWT(token string) bool { return common.LooksLikeJWT(token) }

// CanPublish reports whether claims permit publishing over the given transport.
func CanPublish(c *Claims, transport string) bool {
	return c.Pub == "all" || c.Pub == transport
}
