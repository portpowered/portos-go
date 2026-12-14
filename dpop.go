package portos

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// DPoP signs RFC 9449 proof-of-possession proofs with one ES256 (P-256) key, and remembers the
// DPoP-Nonce each server sends. One DPoP value is shared by a client and its token sources, so
// tokens bound to the key at the token endpoint are presented with proofs from the same key.
//
// The key is any crypto.Signer with a P-256 ECDSA public key, so it can live in a hardware module
// or a cloud KMS; NewDPoP(nil) generates an in-memory key. A DPoP is safe for concurrent use.
// Proofs and keys are secrets: never log them.
type DPoP struct {
	// Clock supplies the proof's iat; it defaults to SystemClock. Set it before first use.
	Clock Clock

	key        crypto.Signer
	jwk        map[string]string
	thumbprint string

	mu     sync.Mutex
	nonces map[string]string // origin -> latest DPoP-Nonce
}

// GenerateDPoPKey returns a new in-memory P-256 key for NewDPoP. Persist it (x509.MarshalECPrivateKey)
// to keep refresh tokens bound to it usable across restarts.
func GenerateDPoPKey() (*ecdsa.PrivateKey, error) {
	return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
}

// NewDPoP returns a proof signer for key, which must have a P-256 ECDSA public key. A nil key
// generates an in-memory one.
func NewDPoP(key crypto.Signer) (*DPoP, error) {
	if key == nil {
		k, err := GenerateDPoPKey()
		if err != nil {
			return nil, fmt.Errorf("portos: generate DPoP key: %w", err)
		}
		key = k
	}
	pub, ok := key.Public().(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, errors.New("portos: DPoP key must be a P-256 ECDSA key (ES256)")
	}
	// The uncompressed point is 0x04 || X || Y, each 32 bytes.
	point, err := pub.ECDH()
	if err != nil {
		return nil, fmt.Errorf("portos: DPoP key: %w", err)
	}
	raw := point.Bytes()
	x := base64.RawURLEncoding.EncodeToString(raw[1:33])
	y := base64.RawURLEncoding.EncodeToString(raw[33:65])
	// RFC 7638 thumbprint: SHA-256 of the required members in lexicographic order.
	sum := sha256.Sum256([]byte(`{"crv":"P-256","kty":"EC","x":"` + x + `","y":"` + y + `"}`))
	return &DPoP{
		Clock:      SystemClock,
		key:        key,
		jwk:        map[string]string{"kty": "EC", "crv": "P-256", "x": x, "y": y},
		thumbprint: base64.RawURLEncoding.EncodeToString(sum[:]),
		nonces:     map[string]string{},
	}, nil
}

// PublicJWK returns the public key as a JWK (kty, crv, x, y).
func (d *DPoP) PublicJWK() map[string]string {
	out := make(map[string]string, len(d.jwk))
	for k, v := range d.jwk {
		out[k] = v
	}
	return out
}

// Thumbprint returns the RFC 7638 JWK thumbprint of the public key: the jkt a bound token names.
func (d *DPoP) Thumbprint() string { return d.thumbprint }

// Proof returns a proof JWT for one request: htm is method, htu is rawURL without its query and
// fragment, and a non-empty accessToken adds ath (base64url SHA-256 of the token). The nonce the
// server last sent for rawURL's origin is included.
func (d *DPoP) Proof(method, rawURL, accessToken string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("portos: DPoP htu: %w", err)
	}
	htu := htuOf(u)
	var jti [16]byte
	if _, err := rand.Read(jti[:]); err != nil {
		return "", err
	}
	clock := d.Clock
	if clock == nil {
		clock = SystemClock
	}
	claims := map[string]any{
		"htm": strings.ToUpper(method),
		"htu": htu,
		"iat": clock.Now().Unix(),
		"jti": base64.RawURLEncoding.EncodeToString(jti[:]),
	}
	if accessToken != "" {
		sum := sha256.Sum256([]byte(accessToken))
		claims["ath"] = base64.RawURLEncoding.EncodeToString(sum[:])
	}
	if n := d.Nonce(rawURL); n != "" {
		claims["nonce"] = n
	}
	header := map[string]any{"typ": "dpop+jwt", "alg": "ES256", "jwk": d.jwk}
	hb, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	cb, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	input := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(cb)
	digest := sha256.Sum256([]byte(input))
	der, err := d.key.Sign(rand.Reader, digest[:], crypto.SHA256)
	if err != nil {
		return "", fmt.Errorf("portos: DPoP sign: %w", err)
	}
	sig, err := rawES256(der)
	if err != nil {
		return "", err
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// Nonce returns the DPoP-Nonce last stored for rawURL's origin.
func (d *DPoP) Nonce(rawURL string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.nonces[originOf(rawURL)]
}

// SetNonce stores nonce for rawURL's origin; the next proof for that origin carries it.
func (d *DPoP) SetNonce(rawURL, nonce string) {
	if nonce == "" {
		return
	}
	d.mu.Lock()
	d.nonces[originOf(rawURL)] = nonce
	d.mu.Unlock()
}

// observe stores the DPoP-Nonce of a response.
func (d *DPoP) observe(resp *http.Response) {
	if d == nil || resp == nil || resp.Request == nil {
		return
	}
	if n := resp.Header.Get("DPoP-Nonce"); n != "" {
		d.SetNonce(resp.Request.URL.String(), n)
	}
}

func htuOf(u *url.URL) string {
	c := *u
	c.RawQuery, c.ForceQuery, c.Fragment, c.RawFragment, c.User = "", false, "", "", nil
	c.Scheme, c.Host = strings.ToLower(c.Scheme), strings.ToLower(c.Host)
	return c.String()
}

func originOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

// rawES256 converts an ASN.1 ECDSA signature to the JWS form: R and S, 32 bytes each.
func rawES256(der []byte) ([]byte, error) {
	var sig struct{ R, S *big.Int }
	if rest, err := asn1.Unmarshal(der, &sig); err != nil || len(rest) != 0 {
		return nil, errors.New("portos: DPoP signer returned a malformed ECDSA signature")
	}
	out := make([]byte, 64)
	sig.R.FillBytes(out[:32])
	sig.S.FillBytes(out[32:])
	return out, nil
}

// useDPoPNonce reports whether a 401 asks for a DPoP nonce (RFC 9449 section 9).
func useDPoPNonce(resp *http.Response) bool {
	for _, v := range resp.Header.Values("WWW-Authenticate") {
		l := strings.ToLower(v)
		if strings.HasPrefix(strings.TrimSpace(l), "dpop") && strings.Contains(l, "use_dpop_nonce") {
			return true
		}
	}
	return false
}
