package taltest

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"
)

// Issuer is a fake identity provider: discovery, keys, and both flows of a
// sign-in. Its keys and codes are made at run time.
type Issuer struct {
	URL string
	t   testing.TB
	s   *httptest.Server

	mu      sync.Mutex
	rsa     *rsa.PrivateKey
	ec      *ecdsa.PrivateKey
	kid     int
	fetches int
	codes   map[string]url.Values // the authorization request of each code
	devices map[string]int        // polls of each device code

	person    map[string]any // the claims of who signs in at the two flows
	challenge string         // see SetChallenge
}

// SetPerson says who signs in at the two flows from now on.
func (i *Issuer) SetPerson(claims map[string]any) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.person = claims
}

// SetChallenge, if not empty, replaces the PKCE challenge of the next requests,
// as if somebody else had started the flow.
func (i *Issuer) SetChallenge(challenge string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.challenge = challenge
}

// NewIssuer starts an issuer on a loopback address with its own certificate.
func NewIssuer(t testing.TB) *Issuer {
	i := &Issuer{t: t, codes: map[string]url.Values{}, devices: map[string]int{}}
	i.Rotate()
	mux := http.NewServeMux()
	answer := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		answer(w, 200, map[string]any{"issuer": i.URL, "authorization_endpoint": i.URL + "/authorize",
			"token_endpoint": i.URL + "/token", "device_authorization_endpoint": i.URL + "/device",
			"jwks_uri": i.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256", "ES256"}})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, r *http.Request) {
		i.mu.Lock()
		defer i.mu.Unlock()
		i.fetches++
		point, err := i.ec.PublicKey.Bytes()
		if err != nil {
			t.Error(err)
		}
		answer(w, 200, map[string]any{"keys": []map[string]any{
			{"kty": "RSA", "use": "sig", "alg": "RS256", "kid": fmt.Sprint("rsa", i.kid),
				"n": b64(i.rsa.N.Bytes()), "e": b64(big.NewInt(int64(i.rsa.E)).Bytes())},
			{"kty": "EC", "use": "sig", "alg": "ES256", "kid": fmt.Sprint("ec", i.kid), "crv": "P-256",
				"x": b64(point[1:33]), "y": b64(point[33:])},
		}})
	})
	mux.HandleFunc("GET /authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		to, err := url.Parse(q.Get("redirect_uri"))
		if err != nil || to.Scheme != "http" || to.Hostname() != "127.0.0.1" ||
			q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" {
			http.Error(w, "bad request", 400)
			return
		}
		code := random()
		i.mu.Lock()
		if i.challenge != "" {
			q.Set("code_challenge", i.challenge)
		}
		i.codes[code] = q
		i.mu.Unlock()
		to.RawQuery = url.Values{"code": {code}, "state": {q.Get("state")}}.Encode()
		http.Redirect(w, r, to.String(), http.StatusFound)
	})
	mux.HandleFunc("POST /device", func(w http.ResponseWriter, r *http.Request) {
		code := random()
		i.mu.Lock()
		i.devices[code] = 0
		i.mu.Unlock()
		answer(w, 200, map[string]any{"device_code": code, "user_code": "ABCD-EFGH",
			"verification_uri": i.URL + "/activate", "expires_in": 60, "interval": 1})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		refuse := func(why string) { answer(w, 400, map[string]any{"error": why}) }
		client := r.FormValue("client_id")
		switch r.FormValue("grant_type") {
		case "authorization_code":
			i.mu.Lock()
			q, ok := i.codes[r.FormValue("code")]
			delete(i.codes, r.FormValue("code"))
			i.mu.Unlock()
			sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
			if !ok || q.Get("client_id") != client || q.Get("redirect_uri") != r.FormValue("redirect_uri") ||
				q.Get("code_challenge") != b64(sum[:]) {
				refuse("invalid_grant")
				return
			}
		case "urn:ietf:params:oauth:grant-type:device_code":
			i.mu.Lock()
			polls, ok := i.devices[r.FormValue("device_code")]
			i.devices[r.FormValue("device_code")] = polls + 1
			i.mu.Unlock()
			if !ok {
				refuse("invalid_grant")
				return
			}
			if polls == 0 {
				refuse("authorization_pending")
				return
			}
		default:
			refuse("unsupported_grant_type")
			return
		}
		i.mu.Lock()
		claims := maps.Clone(i.person)
		i.mu.Unlock()
		claims["aud"] = client
		answer(w, 200, map[string]any{"access_token": random(), "token_type": "Bearer", "id_token": i.Token(claims)})
	})
	i.s = httptest.NewTLSServer(mux)
	t.Cleanup(i.s.Close)
	i.URL = i.s.URL
	return i
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func random() string {
	var b [16]byte
	rand.Read(b[:])
	return b64(b[:])
}

// Transport trusts the certificate of the issuer.
func (i *Issuer) Transport() http.RoundTripper { return i.s.Client().Transport }

// Certificate is that of the issuer, for SSL_CERT_FILE of another process.
func (i *Issuer) Certificate() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: i.s.Certificate().Raw})
}

// Rotate replaces the keys by new ones with new names.
func (i *Issuer) Rotate() {
	r, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		i.t.Fatal(err)
	}
	e, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		i.t.Fatal(err)
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.rsa, i.ec, i.kid = r, e, i.kid+1
}

// KeyFetches counts how often the keys were asked for.
func (i *Issuer) KeyFetches() int {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.fetches
}

// Token signs claims with RS256. iss, iat and exp (5 minutes) are added if they
// are not there; a nil value leaves a claim out.
func (i *Issuer) Token(claims map[string]any) string { return i.Sign("RS256", claims) }

// Sign is Token with an algorithm: RS256, ES256, and the two that must be
// refused, none and HS256 with the public key as the secret.
func (i *Issuer) Sign(alg string, claims map[string]any) string {
	i.mu.Lock()
	defer i.mu.Unlock()
	now := time.Now().Unix()
	all := map[string]any{"iss": i.URL, "iat": now, "exp": now + 300}
	maps.Copy(all, claims)
	maps.DeleteFunc(all, func(_ string, v any) bool { return v == nil })
	kid := fmt.Sprint("rsa", i.kid)
	if alg == "ES256" {
		kid = fmt.Sprint("ec", i.kid)
	}
	head, err := json.Marshal(map[string]any{"alg": alg, "typ": "JWT", "kid": kid})
	if err != nil {
		i.t.Fatal(err)
	}
	body, err := json.Marshal(all)
	if err != nil {
		i.t.Fatal(err)
	}
	signed := b64(head) + "." + b64(body)
	sum := sha256.Sum256([]byte(signed))
	var sig []byte
	switch alg {
	case "RS256":
		sig, err = rsa.SignPKCS1v15(rand.Reader, i.rsa, crypto.SHA256, sum[:])
	case "ES256":
		var r, s *big.Int
		if r, s, err = ecdsa.Sign(rand.Reader, i.ec, sum[:]); err == nil {
			sig = append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...)
		}
	case "HS256":
		var der []byte
		if der, err = x509.MarshalPKIXPublicKey(&i.rsa.PublicKey); err == nil {
			m := hmac.New(sha256.New, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
			m.Write([]byte(signed))
			sig = m.Sum(nil)
		}
	case "none":
	default:
		i.t.Fatal("unknown algorithm " + alg)
	}
	if err != nil {
		i.t.Fatal(err)
	}
	return signed + "." + b64(sig)
}
