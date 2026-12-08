package relay

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const secret = "0123456789abcdef0123456789abcdef-relay"

// seen is what one fake upstream was asked.
type seen struct {
	mu   sync.Mutex
	reqs []*http.Request
	body [][]byte
}

func (s *seen) last(t *testing.T) (*http.Request, []byte) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.reqs) == 0 {
		t.Fatal("the upstream wasn't called")
	}
	return s.reqs[len(s.reqs)-1], s.body[len(s.body)-1]
}

func (s *seen) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.reqs)
}

// rig is a relay with fake Google and Expo behind it, and a China-side client in front.
type rig struct {
	srv      *Server
	relay    *httptest.Server
	upstream *seen
	client   *http.Client
	clock    atomic.Int64 // the relay's clock, in unix seconds
}

func (r *rig) now() time.Time          { return time.Unix(r.clock.Load(), 0) }
func (r *rig) advance(d time.Duration) { r.clock.Add(int64(d / time.Second)) }

func newRig(t *testing.T, reply func(w http.ResponseWriter, r *http.Request)) *rig {
	t.Helper()
	up := &seen{}
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		up.mu.Lock()
		up.reqs = append(up.reqs, r)
		up.body = append(up.body, b)
		up.mu.Unlock()
		if reply != nil {
			reply(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "upstream=1")
		w.Header().Set("Cache-Control", "public, max-age=100")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(fake.Close)
	s, err := NewServer(secret, "space.herosagent.synagent", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	s.Upstreams = Upstreams{Certs: fake.URL + "/oauth2/v3/certs", Token: fake.URL + "/token", Play: fake.URL, Push: fake.URL + "/--/api/v2/push/send"}
	r := &rig{srv: s, upstream: up}
	r.clock.Store(time.Now().Unix())
	s.now = r.now
	r.relay = httptest.NewServer(s.Handler())
	t.Cleanup(r.relay.Close)
	signer, err := NewSigner(r.relay.URL, secret, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.client = &http.Client{Transport: signer}
	return r
}

func (r *rig) do(t *testing.T, c *http.Client, method, path, ctype string, body []byte, hdr map[string]string) (*http.Response, string) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, r.relay.URL+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

const playPath = "/androidpublisher/v3/applications/space.herosagent.synagent/purchases/products/credits_100/tokens/abc.DEF-123_x"

func TestForwardsTheAllowlist(t *testing.T) {
	r := newRig(t, nil)
	bearer := map[string]string{"Authorization": "Bearer at", "Cookie": "c=1", "X-Forwarded-For": "1.2.3.4"}
	cases := []struct {
		name, method, path, ctype, body, upPath string
		hdr                                     map[string]string
		wantAuth                                string
	}{
		{"certs", "GET", PathCerts, "", "", "/oauth2/v3/certs", map[string]string{"Authorization": "Bearer leak"}, ""},
		{"token", "POST", PathToken, "application/x-www-form-urlencoded", "grant_type=x&assertion=a.b.c", "/token", nil, ""},
		{"push", "POST", PathPush, "application/json; charset=utf-8", `{"to":"ExponentPushToken[x]"}`, "/--/api/v2/push/send", nil, ""},
		{"play get", "GET", playPath, "", "", playPath, bearer, "Bearer at"},
		{"play consume", "POST", playPath + ":consume", "", "", playPath + ":consume", bearer, "Bearer at"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var body []byte
			if c.body != "" {
				body = []byte(c.body)
			}
			resp, got := r.do(t, r.client, c.method, c.path, c.ctype, body, c.hdr)
			if resp.StatusCode != 200 || got != `{"ok":true}` {
				t.Fatalf("status %d body %q", resp.StatusCode, got)
			}
			if resp.Header.Get("Set-Cookie") != "" || resp.Header.Get("Cache-Control") == "" || resp.Header.Get("Content-Type") != "application/json" {
				t.Fatalf("response headers: %v", resp.Header)
			}
			req, upBody := r.upstream.last(t)
			if req.Method != c.method || req.URL.Path != c.upPath || string(upBody) != c.body {
				t.Fatalf("upstream got %s %s %q", req.Method, req.URL.Path, upBody)
			}
			if req.Header.Get("Authorization") != c.wantAuth {
				t.Fatalf("authorization forwarded: %q", req.Header.Get("Authorization"))
			}
			for _, h := range []string{HeaderSignature, HeaderNonce, HeaderTimestamp, "Cookie", "X-Forwarded-For"} {
				if req.Header.Get(h) != "" {
					t.Fatalf("%s reached the upstream", h)
				}
			}
		})
	}
}

func TestRefusesWhatIsNotAllowed(t *testing.T) {
	r := newRig(t, nil)
	cases := []struct {
		name, method, path, ctype, body string
		hdr                             map[string]string
		want                            int
	}{
		{"another path", "GET", "/oauth2/v1/certs", "", "", nil, 404},
		{"open proxy attempt", "GET", "/https://evil.example/", "", "", nil, 404},
		{"another package", "GET", strings.Replace(playPath, "space.herosagent.synagent", "com.other.app", 1), "", "", map[string]string{"Authorization": "Bearer at"}, 404},
		{"subscriptions", "GET", strings.Replace(playPath, "/products/", "/subscriptions/", 1), "", "", map[string]string{"Authorization": "Bearer at"}, 404},
		{"dot token", "GET", strings.Replace(playPath, "abc.DEF-123_x", "..", 1), "", "", map[string]string{"Authorization": "Bearer at"}, 404},
		{"escaped slash", "GET", strings.Replace(playPath, "abc.DEF-123_x", "a%2Fb", 1), "", "", map[string]string{"Authorization": "Bearer at"}, 404},
		{"wrong method on certs", "POST", PathCerts, "application/json", "{}", nil, 405},
		{"get on token", "GET", PathToken, "", "", nil, 405},
		{"consume by GET", "GET", playPath + ":consume", "", "", map[string]string{"Authorization": "Bearer at"}, 405},
		{"query string", "GET", PathCerts + "?url=https://evil.example", "", "", nil, 400},
		{"token as json", "POST", PathToken, "application/json", "{}", nil, 415},
		{"push as form", "POST", PathPush, "application/x-www-form-urlencoded", "a=b", nil, 415},
		{"play without an access token", "GET", playPath, "", "", nil, 401},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var body []byte
			if c.body != "" {
				body = []byte(c.body)
			}
			if resp, _ := r.do(t, r.client, c.method, c.path, c.ctype, body, c.hdr); resp.StatusCode != c.want {
				t.Fatalf("status %d, want %d", resp.StatusCode, c.want)
			}
		})
	}
	if n := r.upstream.count(); n != 0 {
		t.Fatalf("%d refused requests reached the upstream", n)
	}
}

func TestAuthAndReplay(t *testing.T) {
	r := newRig(t, nil)
	plain := &http.Client{}
	// No signature at all, and the health check, which needs none.
	if resp, _ := r.do(t, plain, "GET", PathCerts, "", nil, nil); resp.StatusCode != 401 {
		t.Fatalf("unsigned: %d", resp.StatusCode)
	}
	if resp, body := r.do(t, plain, "GET", "/healthz", "", nil, nil); resp.StatusCode != 200 || body != "ok\n" {
		t.Fatalf("healthz: %d %q", resp.StatusCode, body)
	}

	// A request signed by hand, so it can be sent twice or altered.
	signed := func(key, method, path string, ts int64, nonce string, body []byte) map[string]string {
		return map[string]string{HeaderTimestamp: strconv.FormatInt(ts, 10), HeaderNonce: nonce, HeaderSignature: Sign(key, method, path, ts, nonce, body)}
	}
	ts := r.now().Unix()
	n1 := strings.Repeat("a", 32)
	if resp, _ := r.do(t, plain, "GET", PathCerts, "", nil, signed(secret, "GET", PathCerts, ts, n1, nil)); resp.StatusCode != 200 {
		t.Fatalf("hand-signed: %d", resp.StatusCode)
	}
	if resp, _ := r.do(t, plain, "GET", PathCerts, "", nil, signed(secret, "GET", PathCerts, ts, n1, nil)); resp.StatusCode != 401 {
		t.Fatalf("replay: %d", resp.StatusCode)
	}
	n := 0
	next := func() string { n++; return strings.Repeat(strconv.Itoa(n%10), 32) }
	bad := []struct {
		name string
		hdr  map[string]string
		body []byte
	}{
		{"wrong secret", signed("another-secret-another-secret-0000", "GET", PathCerts, ts, next(), nil), nil},
		{"too old", signed(secret, "GET", PathCerts, ts-61, next(), nil), nil},
		{"from the future", signed(secret, "GET", PathCerts, ts+61, next(), nil), nil},
		{"signed for another path", signed(secret, "GET", PathToken, ts, next(), nil), nil},
		{"signed for another body", signed(secret, "POST", PathPush, ts, next(), []byte(`{"to":"a"}`)), []byte(`{"to":"b"}`)},
		{"short nonce", signed(secret, "GET", PathCerts, ts, "abc", nil), nil},
	}
	for _, c := range bad {
		path, method := PathCerts, "GET"
		if c.body != nil {
			path, method = PathPush, "POST"
		}
		if resp, _ := r.do(t, plain, method, path, "application/json", c.body, c.hdr); resp.StatusCode != 401 {
			t.Fatalf("%s: %d", c.name, resp.StatusCode)
		}
	}
	if got := r.upstream.count(); got != 1 {
		t.Fatalf("upstream calls: %d, want 1", got)
	}
	// Inside the window, a little clock drift is fine.
	r.advance(30 * time.Second)
	if resp, _ := r.do(t, r.client, "GET", PathCerts, "", nil, nil); resp.StatusCode != 200 {
		t.Fatalf("drift: %d", resp.StatusCode)
	}
}

func TestSizeCapsAndUpstreamFailures(t *testing.T) {
	var big atomic.Bool
	r := newRig(t, func(w http.ResponseWriter, req *http.Request) {
		if big.Load() {
			_, _ = w.Write(bytes.Repeat([]byte("x"), MaxResponseBody+10))
			return
		}
		w.WriteHeader(404)
		_, _ = io.WriteString(w, `{"error":"not found"}`)
	})
	// Too much to sign never leaves the China side.
	huge := bytes.Repeat([]byte("x"), MaxRequestBody+1)
	req, _ := http.NewRequest("POST", r.relay.URL+PathPush, bytes.NewReader(huge))
	req.Header.Set("Content-Type", "application/json")
	if _, err := r.client.Do(req); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("signer sent an oversized body: %v", err)
	}
	// And the relay refuses it from anyone who signs it anyway.
	ts, nonce := r.now().Unix(), strings.Repeat("b", 32)
	resp, _ := r.do(t, &http.Client{}, "POST", PathPush, "application/json", huge,
		map[string]string{HeaderTimestamp: strconv.FormatInt(ts, 10), HeaderNonce: nonce, HeaderSignature: Sign(secret, "POST", PathPush, ts, nonce, huge)})
	if resp.StatusCode != 413 {
		t.Fatalf("oversized: %d", resp.StatusCode)
	}
	// An upstream's own error comes back as it is.
	if resp, body := r.do(t, r.client, "GET", PathCerts, "", nil, nil); resp.StatusCode != 404 || !strings.Contains(body, "not found") {
		t.Fatalf("upstream 404: %d %q", resp.StatusCode, body)
	}
	// A reply too big to be what we asked for is dropped.
	big.Store(true)
	if resp, _ := r.do(t, r.client, "GET", PathCerts, "", nil, nil); resp.StatusCode != 502 {
		t.Fatalf("oversized reply: %d", resp.StatusCode)
	}
	// An upstream that's down.
	r.srv.Upstreams.Certs = "http://127.0.0.1:1/certs"
	if resp, _ := r.do(t, r.client, "GET", PathCerts, "", nil, nil); resp.StatusCode != 502 {
		t.Fatalf("unreachable upstream: %d", resp.StatusCode)
	}
}

func TestSignerOnlySignsTheRelay(t *testing.T) {
	var got http.Header
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Header.Clone() }))
	defer other.Close()
	c, err := NewClient("https://relay.example.com", secret, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Get(other.URL + "/google/certs")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got.Get(HeaderSignature) != "" || got.Get(HeaderNonce) != "" {
		t.Fatal("a request to another host was signed")
	}
	if _, err := NewClient("https://relay.example.com", "short", time.Second); err == nil {
		t.Fatal("a short secret was accepted")
	}
	if _, err := NewClient("relay.example.com", secret, time.Second); err == nil {
		t.Fatal("a url without a scheme was accepted")
	}
	if _, err := NewServer(secret, "", 0); err == nil {
		t.Fatal("a relay without a package was accepted")
	}
}
