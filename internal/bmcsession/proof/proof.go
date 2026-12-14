// Package proof signs and verifies the per-request proof a BMC session
// connector sends to its site gateway. The proof shows that the request comes
// from the holder of the session's private key, and binds the signature to
// the request's method, target and body, to the session's relay route, to
// the gateway's audience, to a time and to a single-use nonce.
package proof

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// Version names this proof format. It is part of every signed message.
	Version = "fleet-bmc-session-proof/v1"
	// ClockSkew is how far a proof's timestamp may differ from the
	// verifier's clock.
	ClockSkew = 30 * time.Second
	// KeyPrefix starts the text form of a session public key.
	KeyPrefix = "ed25519:"
)

// Request headers that carry a proof. The route and audience are not sent:
// the gateway verifies against its own.
const (
	HeaderTimestamp = "X-Fleet-Session-Timestamp"
	HeaderNonce     = "X-Fleet-Session-Nonce"
	HeaderSignature = "X-Fleet-Session-Signature"
)

// Request is what a proof covers.
type Request struct {
	Method string
	// Target is the request target as sent on the wire: the escaped path and
	// any query.
	Target string
	// Body is the complete request body.
	Body []byte
	// Route is the session's relay route ID.
	Route string
	// Audience is the gateway's identity.
	Audience string
}

// Proof is the signed part of a request.
type Proof struct {
	Timestamp string
	Nonce     string
	Signature string
}

// FormatPublicKey returns the text form of a session public key:
// "ed25519:" and the standard base64 of the key.
func FormatPublicKey(key ed25519.PublicKey) string {
	return KeyPrefix + base64.StdEncoding.EncodeToString(key)
}

// ParsePublicKey reads the text form FormatPublicKey writes.
func ParsePublicKey(text string) (ed25519.PublicKey, error) {
	encoded, ok := strings.CutPrefix(text, KeyPrefix)
	if !ok {
		return nil, errors.New("session public key must start with " + KeyPrefix)
	}
	key, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, errors.New("session public key is not a base64 Ed25519 key")
	}
	return ed25519.PublicKey(key), nil
}

// Sign signs a request at a time with a fresh random nonce.
func Sign(key ed25519.PrivateKey, req Request, now time.Time) (Proof, error) {
	nonce := make([]byte, 24)
	if _, err := rand.Read(nonce); err != nil {
		return Proof{}, err
	}
	p := Proof{Timestamp: strconv.FormatInt(now.Unix(), 10), Nonce: base64.RawURLEncoding.EncodeToString(nonce)}
	p.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(key, message(req, p.Timestamp, p.Nonce)))
	return p, nil
}

// Verify checks a proof against a request, a public key and a time. It
// consults nonces only after the signature verifies, so an unsigned request
// cannot fill the nonce store. A nil nonces skips the replay check.
func Verify(key ed25519.PublicKey, req Request, p Proof, now time.Time, nonces *Nonces) error {
	if len(key) != ed25519.PublicKeySize {
		return errors.New("invalid session public key")
	}
	ts, err := strconv.ParseInt(p.Timestamp, 10, 64)
	if err != nil {
		return errors.New("missing or malformed proof timestamp")
	}
	at := time.Unix(ts, 0)
	if d := now.Sub(at); d > ClockSkew || d < -ClockSkew {
		return fmt.Errorf("proof timestamp is outside the %s clock skew", ClockSkew)
	}
	if p.Nonce == "" || len(p.Nonce) > 64 {
		return errors.New("missing or malformed proof nonce")
	}
	sig, err := base64.StdEncoding.Strict().DecodeString(p.Signature)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return errors.New("malformed proof signature")
	}
	if !ed25519.Verify(key, message(req, p.Timestamp, p.Nonce), sig) {
		return errors.New("proof signature does not match the request and session key")
	}
	if nonces != nil && !nonces.Use(p.Nonce, at, now) {
		return errors.New("proof nonce was already used")
	}
	return nil
}

// BodyDigest returns the lowercase hex SHA-256 of a body, as signed.
func BodyDigest(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func message(req Request, timestamp, nonce string) []byte {
	// Every field is free of newlines except the body, which is signed only
	// as its digest, so the joined message parses one way.
	return []byte(strings.Join([]string{
		Version,
		req.Method,
		req.Target,
		BodyDigest(req.Body),
		req.Route,
		req.Audience,
		timestamp,
		nonce,
	}, "\n"))
}

// Nonces remembers the nonces of proofs still inside the clock-skew window.
// It is in memory: a gateway serves one connection, and a restarted gateway
// serves a new session with a new key.
type Nonces struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

// Use records a nonce and reports whether it was new. Nonces older than the
// clock-skew window are forgotten, because a proof that old fails the time
// check anyway.
func (n *Nonces) Use(nonce string, at, now time.Time) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.seen == nil {
		n.seen = map[string]time.Time{}
	}
	for seen, when := range n.seen {
		if now.Sub(when) > 2*ClockSkew {
			delete(n.seen, seen)
		}
	}
	if _, ok := n.seen[nonce]; ok {
		return false
	}
	n.seen[nonce] = at
	return true
}
