package relay

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/damonleelcx/ai-social-network/internal/mail"
)

// Upstreams are where the relay's calls go. Only tests change them.
type Upstreams struct {
	Certs string // Google's sign-in keys (JWK)
	Token string // Google's OAuth token exchange, for the Play service account
	Play  string // the Google Play Developer API, as an origin
	Push  string // Expo's push service
}

// Google and Expo themselves.
var DefaultUpstreams = Upstreams{
	Certs: "https://www.googleapis.com/oauth2/v3/certs",
	Token: "https://oauth2.googleapis.com/token",
	Play:  "https://androidpublisher.googleapis.com",
	Push:  "https://exp.host/--/api/v2/push/send",
}

const (
	// MaxResponseBody bounds what comes back: keys, a token, a purchase or a push receipt.
	MaxResponseBody = 1 << 20
	maxNonces       = 100_000
)

// Server is the US side. It holds no data: a nonce cache for replay protection, and nothing else.
type Server struct {
	Secret string
	// PlayPackage is the one Android package whose purchases may be looked up.
	PlayPackage string
	// MaxSkew is how far a request's timestamp may be from the relay's clock. A request is
	// refused after this, so a nonce only has to be remembered for twice as long.
	MaxSkew   time.Duration
	Upstreams Upstreams
	Client    *http.Client
	// Mail is the AWS cluster's mail server, signed in as the one address mail goes out from.
	// Nil turns the mail route off.
	Mail *mail.SMTP

	now    func() time.Time
	mu     sync.Mutex
	nonces map[string]time.Time
}

// NewServer checks the configuration. Zero values take the defaults.
func NewServer(secret, playPackage string, maxSkew time.Duration) (*Server, error) {
	if len(secret) < MinSecretLen {
		return nil, errors.New("relay: the shared secret must be at least 32 characters")
	}
	if !rePackage.MatchString(playPackage) {
		return nil, errors.New("relay: a valid Android package name is required")
	}
	if maxSkew <= 0 {
		maxSkew = time.Minute
	}
	return &Server{Secret: secret, PlayPackage: playPackage, MaxSkew: maxSkew, Upstreams: DefaultUpstreams,
		Client: &http.Client{Timeout: 15 * time.Second, CheckRedirect: noRedirects}}, nil
}

// An upstream that redirects is not followed: the relay only ever talks to its fixed hosts.
func noRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

var (
	rePackage = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]*(\.[a-zA-Z][a-zA-Z0-9_]*)+$`)
	rePlay    = regexp.MustCompile(`^/androidpublisher/v3/applications/([^/]+)/purchases/products/([^/]+)/tokens/([^/:]+)(:consume)?$`)
	reProduct = regexp.MustCompile(`^[a-z0-9][a-z0-9._]{0,139}$`)
	reToken   = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	reNonce   = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

type route struct {
	name        string
	method      string
	upstream    string
	contentType string // required on a request with a body
	passAuth    bool   // forward the caller's Authorization (the Play API's access token)
	mail        bool   // handled here: hand an email to the mail server
}

// match is the allowlist: these calls, and nothing else.
func (s *Server) match(r *http.Request) (*route, int) {
	path := r.URL.EscapedPath()
	switch path {
	case PathCerts:
		return &route{name: "certs", method: http.MethodGet, upstream: s.Upstreams.Certs}, 0
	case PathToken:
		return &route{name: "token", method: http.MethodPost, upstream: s.Upstreams.Token, contentType: "application/x-www-form-urlencoded"}, 0
	case PathPush:
		return &route{name: "push", method: http.MethodPost, upstream: s.Upstreams.Push, contentType: "application/json"}, 0
	case PathMail:
		return &route{name: "mail", method: http.MethodPost, contentType: "application/json", mail: true}, 0
	}
	m := rePlay.FindStringSubmatch(path)
	if m == nil {
		return nil, http.StatusNotFound
	}
	pkg, product, token, consume := m[1], m[2], m[3], m[4] != ""
	if pkg != s.PlayPackage || !reProduct.MatchString(product) || !reToken.MatchString(token) || len(token) > 4096 || strings.Trim(token, ".") == "" {
		return nil, http.StatusNotFound
	}
	rt := &route{name: "play.get", method: http.MethodGet, upstream: strings.TrimRight(s.Upstreams.Play, "/") + path, passAuth: true}
	if consume {
		rt.name, rt.method = "play.consume", http.MethodPost
	}
	return rt, 0
}

// Handler serves /healthz openly and the relay to signed requests only.
func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	m.HandleFunc("/", s.relay)
	return m
}

func refuse(w http.ResponseWriter, code int, reason string) {
	slog.Warn("relay refused", "status", code, "reason", reason)
	http.Error(w, http.StatusText(code), code)
}

func (s *Server) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// fresh remembers a nonce, and is false if it was seen within the window.
func (s *Server) fresh(nonce string, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.nonces == nil {
		s.nonces = map[string]time.Time{}
	}
	if _, seen := s.nonces[nonce]; seen {
		return false, nil
	}
	if len(s.nonces) >= maxNonces {
		for n, at := range s.nonces {
			if now.Sub(at) > 2*s.MaxSkew {
				delete(s.nonces, n)
			}
		}
		if len(s.nonces) >= maxNonces {
			return false, errors.New("nonce cache full")
		}
	}
	s.nonces[nonce] = now
	return true, nil
}

// authorize checks the signature, the clock and the nonce. The empty string means it passed.
func (s *Server) authorize(r *http.Request, body []byte) string {
	tsRaw, nonce, sig := r.Header.Get(HeaderTimestamp), r.Header.Get(HeaderNonce), r.Header.Get(HeaderSignature)
	if tsRaw == "" || nonce == "" || sig == "" {
		return "unsigned"
	}
	ts, err := strconv.ParseInt(tsRaw, 10, 64)
	if err != nil || !reNonce.MatchString(nonce) {
		return "malformed"
	}
	now := s.clock()
	if d := now.Sub(time.Unix(ts, 0)); d > s.MaxSkew || d < -s.MaxSkew {
		return "stale"
	}
	got, err := hex.DecodeString(sig)
	want, _ := hex.DecodeString(Sign(s.Secret, r.Method, r.URL.RequestURI(), ts, nonce, body))
	if err != nil || !hmac.Equal(got, want) {
		return "bad signature"
	}
	ok, err := s.fresh(nonce, now)
	if err != nil {
		return "busy"
	}
	if !ok {
		return "replayed"
	}
	return ""
}

func (s *Server) relay(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxRequestBody))
	if err != nil {
		refuse(w, http.StatusRequestEntityTooLarge, "body too large")
		return
	}
	if why := s.authorize(r, body); why != "" {
		code := http.StatusUnauthorized
		if why == "busy" {
			code = http.StatusServiceUnavailable
		}
		refuse(w, code, why)
		return
	}
	rt, code := s.match(r)
	if rt == nil {
		refuse(w, code, "not on the allowlist")
		return
	}
	if r.Method != rt.method {
		refuse(w, http.StatusMethodNotAllowed, "method")
		return
	}
	if r.URL.RawQuery != "" {
		refuse(w, http.StatusBadRequest, "query")
		return
	}
	if rt.method == http.MethodGet && len(body) > 0 {
		refuse(w, http.StatusBadRequest, "body on a GET")
		return
	}
	if rt.contentType != "" {
		if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != rt.contentType {
			refuse(w, http.StatusUnsupportedMediaType, "content type")
			return
		}
	}
	if rt.mail {
		code, why := s.sendMail(w, body)
		if code != http.StatusOK {
			refuse(w, code, why)
			return
		}
		slog.Info("relay", "route", rt.name, "status", code, "ms", time.Since(start).Milliseconds())
		return
	}
	auth := ""
	if rt.passAuth {
		auth = r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") || len(auth) > 4096 {
			refuse(w, http.StatusUnauthorized, "no access token")
			return
		}
	}
	status, header, out, err := s.forward(r.Context(), rt, body, r.Header.Get("Content-Type"), auth)
	if err != nil {
		slog.Error("relay upstream", "route", rt.name, "err", err)
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
		return
	}
	for _, h := range []string{"Content-Type", "Cache-Control"} {
		if v := header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(out)
	// The route's name only: paths carry purchase tokens, bodies carry tokens and messages.
	slog.Info("relay", "route", rt.name, "status", status, "ms", time.Since(start).Milliseconds())
}

// forward makes the call with a fresh request: none of the caller's headers but the few named.
func (s *Server) forward(ctx context.Context, rt *route, body []byte, contentType, auth string) (int, http.Header, []byte, error) {
	var rd io.Reader = http.NoBody
	if len(body) > 0 {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, rt.method, rt.upstream, rd)
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("User-Agent", "synagent-relay/1")
	req.Header.Set("Accept", "application/json")
	if len(body) > 0 {
		req.Header.Set("Content-Type", contentType)
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	client := s.Client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second, CheckRedirect: noRedirects}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBody+1))
	if err != nil {
		return 0, nil, nil, err
	}
	if len(out) > MaxResponseBody {
		return 0, nil, nil, errors.New("response too large")
	}
	return resp.StatusCode, resp.Header, out, nil
}
