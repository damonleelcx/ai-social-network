// Package relay carries the few calls the China copy can't make itself, through a small
// service on the US side (cmd/usrelay). Google's sign-in keys, Google Play's purchase API and
// Expo's push service are blocked from mainland China, and its email goes out through the AWS
// cluster's mail server; everything else stays in China.
//
// The China copy signs each request with a shared secret: an HMAC over the method, the path,
// a timestamp, a random nonce and the body. The relay refuses anything unsigned, stale or
// replayed, and forwards only a fixed list of calls to a fixed list of hosts (see server.go).
package relay

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	HeaderTimestamp = "X-Synagent-Relay-Timestamp"
	HeaderNonce     = "X-Synagent-Relay-Nonce"
	HeaderSignature = "X-Synagent-Relay-Signature"

	// MinSecretLen matches the peer link's rule for its shared secret.
	MinSecretLen = 32
	// MaxRequestBody bounds what the China copy sends: a token exchange or one push is a few KB.
	MaxRequestBody = 64 << 10
)

// Paths on the relay. The Play API keeps Google's own path, so its base URL is the relay's.
const (
	PathCerts = "/google/certs"
	PathToken = "/google/token"
	PathPush  = "/expo/push"
)

// Sign is the hex HMAC-SHA256 of one request. uri is the path and query as sent.
func Sign(secret, method, uri string, ts int64, nonce string, body []byte) string {
	sum := sha256.Sum256(body)
	m := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(m, "%s\n%s\n%d\n%s\n%s", method, uri, ts, nonce, hex.EncodeToString(sum[:]))
	return hex.EncodeToString(m.Sum(nil))
}

// Signer is a transport that signs requests to the relay and passes every other request
// through untouched, so the secret never reaches any other host.
type Signer struct {
	Base   http.RoundTripper
	Secret string
	relay  *url.URL
	now    func() time.Time
}

// NewSigner signs requests whose URL starts with relayURL.
func NewSigner(relayURL, secret string, base http.RoundTripper) (*Signer, error) {
	if len(secret) < MinSecretLen {
		return nil, fmt.Errorf("relay: the shared secret must be at least %d characters", MinSecretLen)
	}
	u, err := url.Parse(strings.TrimRight(relayURL, "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.RawQuery != "" {
		return nil, fmt.Errorf("relay: bad url %q", relayURL)
	}
	if base == nil {
		base = http.DefaultTransport
	}
	return &Signer{Base: base, Secret: secret, relay: u, now: time.Now}, nil
}

// NewClient is an HTTP client for outside calls that signs those going to the relay.
func NewClient(relayURL, secret string, timeout time.Duration) (*http.Client, error) {
	s, err := NewSigner(relayURL, secret, nil)
	if err != nil {
		return nil, err
	}
	return &http.Client{Transport: s, Timeout: timeout}, nil
}

func (s *Signer) isRelay(u *url.URL) bool {
	return u.Scheme == s.relay.Scheme && u.Host == s.relay.Host &&
		(s.relay.Path == "" || u.Path == s.relay.Path || strings.HasPrefix(u.Path, s.relay.Path+"/"))
}

func (s *Signer) RoundTrip(req *http.Request) (*http.Response, error) {
	if !s.isRelay(req.URL) {
		return s.Base.RoundTrip(req)
	}
	var body []byte
	if req.Body != nil && req.Body != http.NoBody {
		b, err := io.ReadAll(io.LimitReader(req.Body, MaxRequestBody+1))
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
		if len(b) > MaxRequestBody {
			return nil, errors.New("relay: request body too large")
		}
		body = b
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	ts := s.now().Unix()
	n := hex.EncodeToString(nonce)
	// A RoundTripper mustn't change the caller's request.
	out := req.Clone(req.Context())
	out.Body = io.NopCloser(bytes.NewReader(body))
	out.ContentLength = int64(len(body))
	out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	out.Header.Set(HeaderTimestamp, strconv.FormatInt(ts, 10))
	out.Header.Set(HeaderNonce, n)
	out.Header.Set(HeaderSignature, Sign(s.Secret, out.Method, out.URL.RequestURI(), ts, n, body))
	return s.Base.RoundTrip(out)
}
