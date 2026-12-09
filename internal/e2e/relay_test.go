package e2e

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/damonleelcx/ai-social-network/internal/billing"
	"github.com/damonleelcx/ai-social-network/internal/config"
	"github.com/damonleelcx/ai-social-network/internal/externalauth"
	"github.com/damonleelcx/ai-social-network/internal/mail"
	"github.com/damonleelcx/ai-social-network/internal/mail/mailtest"
	"github.com/damonleelcx/ai-social-network/internal/notify"
	"github.com/damonleelcx/ai-social-network/internal/relay"
)

// The China copy can't reach Google or Expo, so it goes through the US relay. This wires the
// China side from its configuration the way cmd/synagent does, runs a real relay in front of a
// fake Google and a fake Expo, and walks the Play app's three outside calls through it: signing
// in with Google, buying credits on Google Play, and getting a push notification.
func TestPlayAppThroughUSRelay(t *testing.T) {
	e := setup(t)
	const secret = "0123456789abcdef0123456789abcdef-relay-e2e"
	enc := base64.RawURLEncoding

	signKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	saKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	// Fake Google and fake Expo, each recording what reached it.
	var mu sync.Mutex
	var calls []string
	var pushes []map[string]any
	consumed := 0
	purchaseOwner := ""
	record := func(r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		for _, h := range []string{relay.HeaderSignature, relay.HeaderNonce, relay.HeaderTimestamp} {
			if r.Header.Get(h) != "" {
				t.Errorf("%s reached Google or Expo", h)
			}
		}
	}
	google := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record(r)
		switch {
		case r.URL.Path == "/oauth2/v3/certs":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
				"kid": "k1", "n": enc.EncodeToString(signKey.N.Bytes()), "e": enc.EncodeToString(big.NewInt(int64(signKey.E)).Bytes())}}})
		case r.URL.Path == "/token":
			_ = r.ParseForm()
			parts := strings.Split(r.PostForm.Get("assertion"), ".")
			if len(parts) != 3 {
				w.WriteHeader(400)
				return
			}
			// Google only accepts an assertion addressed to its own token endpoint, whatever
			// path the request took to get here.
			body, _ := enc.DecodeString(parts[1])
			var c struct{ Aud string }
			_ = json.Unmarshal(body, &c)
			if c.Aud != "https://oauth2.googleapis.com/token" {
				t.Errorf("assertion addressed to %q", c.Aud)
				w.WriteHeader(400)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "expires_in": 3600})
		case strings.HasPrefix(r.URL.Path, "/androidpublisher/v3/applications/space.herosagent.synagent/purchases/products/credits_100/tokens/"):
			if r.Header.Get("Authorization") != "Bearer at" {
				w.WriteHeader(401)
				return
			}
			if strings.HasSuffix(r.URL.Path, ":consume") {
				mu.Lock()
				consumed++
				mu.Unlock()
				w.WriteHeader(204)
				return
			}
			mu.Lock()
			owner := purchaseOwner
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"purchaseState": 0, "obfuscatedExternalAccountId": billing.GoogleAccountTag(owner)})
		default:
			w.WriteHeader(404)
		}
	}))
	defer google.Close()
	expo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record(r)
		var p map[string]any
		_ = json.NewDecoder(r.Body).Decode(&p)
		mu.Lock()
		pushes = append(pushes, p)
		mu.Unlock()
		_, _ = io.WriteString(w, `{"data":{"status":"ok"}}`)
	}))
	defer expo.Close()

	// The US relay, pointed at the fakes.
	rs, err := relay.NewServer(secret, "space.herosagent.synagent", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	rs.Upstreams = relay.Upstreams{Certs: google.URL + "/oauth2/v3/certs", Token: google.URL + "/token", Play: google.URL, Push: expo.URL + "/--/api/v2/push/send"}
	relaySrv := httptest.NewServer(rs.Handler())
	defer relaySrv.Close()

	// The China copy's configuration: a relay URL and its secret, nothing else about Google.
	for k, v := range map[string]string{
		"SYN_DATABASE_URL": "postgres://unused", "SYN_MONGO_URL": "mongodb://unused", "SYN_PHOTO_DIR": t.TempDir(),
		"SYN_REGION": "cn", "SYN_RELAY_URL": relaySrv.URL + "/", "SYN_RELAY_SECRET": secret,
		"SYN_GOOGLE_CERTS_URL": "", "SYN_GOOGLE_TOKEN_URL": "", "SYN_GOOGLE_PLAY_API_URL": "", "SYN_EXPO_PUSH_URL": "",
	} {
		t.Setenv(k, v)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GoogleCertsURL != relaySrv.URL+"/google/certs" || cfg.GoogleTokenURL != relaySrv.URL+"/google/token" ||
		cfg.GooglePlayAPIURL != relaySrv.URL || cfg.ExpoPushURL != relaySrv.URL+"/expo/push" {
		t.Fatalf("relay config: %+v", cfg)
	}
	outbound, err := relay.NewClient(cfg.RelayURL, cfg.RelaySecret, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	e.srv.GoogleLogin = &externalauth.Google{ClientID: "web-client", CertsURL: cfg.GoogleCertsURL, HTTP: outbound}
	gp := &billing.GooglePlay{PackageName: "space.herosagent.synagent", ClientEmail: "sa@example.com", PrivateKey: saKey}
	gp.APIURL, gp.TokenURL, gp.HTTP = cfg.GooglePlayAPIURL, cfg.GoogleTokenURL, outbound
	e.billing.Google = gp

	// 1. Google sign-in: the ID token is checked against keys fetched through the relay.
	head, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "k1"})
	claims, _ := json.Marshal(map[string]any{"iss": "https://accounts.google.com", "aud": "web-client", "sub": "g-play-1",
		"email": "play@example.com", "email_verified": true, "name": "Pia", "exp": time.Now().Add(time.Hour).Unix()})
	unsigned := enc.EncodeToString(head) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(unsigned))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, signKey, crypto.SHA256, sum[:])
	var in authReply
	(&client{t: t, e: e}).do("POST", "/v1/auth/google", map[string]any{"id_token": unsigned + "." + enc.EncodeToString(sig), "accept_terms": true}, 201, &in)
	if in.Token == "" || in.User.Email != "play@example.com" {
		t.Fatalf("sign-in through the relay: %+v", in)
	}
	pia := &client{t: t, e: e, token: in.Token, id: in.User.ID}

	// 2. A Play purchase: token exchange, lookup and consume, all through the relay.
	mu.Lock()
	purchaseOwner = pia.id
	mu.Unlock()
	pia.do("POST", "/v1/credits/google/verify", map[string]any{"product_id": "credits_100", "purchase_token": "tok.ABC-123_z"}, 200, nil)
	var st billing.Status
	pia.do("GET", "/v1/credits", nil, 200, &st)
	if st.Balance != 100 {
		t.Fatalf("balance after a Play purchase through the relay: %d", st.Balance)
	}
	mu.Lock()
	if consumed != 1 {
		t.Errorf("consumed %d times", consumed)
	}
	mu.Unlock()

	// 3. A push notification.
	const pushToken = "ExponentPushToken[relay-e2e]"
	pia.do("POST", "/v1/push-tokens", map[string]any{"token": pushToken, "platform": "android"}, 200, nil)
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO notifications (user_id, kind, title, body) VALUES ($1,'test','Through the relay','hello')`, pia.id); err != nil {
		t.Fatal(err)
	}
	if n := notify.PushDue(context.Background(), e.pool, cfg.ExpoPushURL, outbound); n < 1 {
		t.Fatalf("pushed %d", n)
	}
	mu.Lock()
	found := false
	for _, p := range pushes {
		if p["to"] == pushToken && p["title"] == "Through the relay" {
			found = true
		}
	}
	got := strings.Join(calls, "\n")
	mu.Unlock()
	if !found {
		t.Fatalf("Expo never got the push: %v", pushes)
	}
	for _, want := range []string{"GET /oauth2/v3/certs", "POST /token", "GET /androidpublisher/", "POST /androidpublisher/", "POST /--/api/v2/push/send"} {
		if !strings.Contains(got, want) {
			t.Fatalf("no %q among the calls that went out:\n%s", want, got)
		}
	}

	// 4. Email: the China copy's mail goes through the relay to the AWS mail server, from the
	// support address only.
	smtp := mailtest.Start(t, "mail.heros-agent.space", "support@heros-agent.space", "mail-password")
	rs.Mail = &mail.SMTP{Host: "mail.heros-agent.space", Port: 587, Addr: smtp.Addr, User: "support@heros-agent.space", Pass: "mail-password",
		From: "support@heros-agent.space", TLS: &tls.Config{RootCAs: smtp.Roots, MinVersion: tls.VersionTLS12}}
	t.Setenv("SYN_MAIL_VIA_RELAY", "true")
	if cfg, err = config.Load(); err != nil || !cfg.MailViaRelay {
		t.Fatalf("mail via relay: %v", err)
	}
	e.auth.Mailer = &relay.Mailer{Client: outbound, URL: cfg.RelayURL + relay.PathMail}
	var su authReply
	(&client{t: t, e: e}).do("POST", "/v1/auth/signup", map[string]any{"email": "mia@example.com", "password": "correct horse battery", "name": "Mia", "accept_terms": true}, 201, &su)
	got2 := smtp.Messages()
	if len(got2) != 1 || got2[0].From != "support@heros-agent.space" || got2[0].To[0] != "mia@example.com" || !regexp.MustCompile(`\b\d{6}\b`).MatchString(got2[0].Data) {
		t.Fatalf("the verification email through the relay: %+v", got2)
	}

	// And the relay is no open door: unsigned, nothing gets through.
	resp, err := http.Get(relaySrv.URL + "/google/certs")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("unsigned request to the relay: %d", resp.StatusCode)
	}
}
