package e2e

import (
	"testing"

	"github.com/damonleelcx/ai-social-network/internal/httpapi"
	"github.com/damonleelcx/ai-social-network/internal/migrate"
)

// The US copy's accounts move to China (cmd/migrate-us-to-cn). While moving, the US copy is
// read-only; afterwards the China copy serves a moved account's existing session itself, even
// with the peer link still configured and the US copy gone.
func TestMovedAccountIsServedInChina(t *testing.T) {
	us := setup(t)
	cn := setup(t)
	const secret = "0123456789abcdef0123456789abcdef-move"
	link := func(e *env, region string, other *env) {
		p, err := httpapi.NewPeer(region, other.api.URL, secret)
		if err != nil {
			t.Fatal(err)
		}
		e.srv.Peer = p
		e.auth.TokenPrefix = httpapi.TokenPrefix(region)
	}
	link(us, "us", cn)
	link(cn, "cn", us)
	us.rehandle()
	cn.rehandle()

	ada := us.signup(t, "Ada", "ada@example.com")
	ada.verify()

	// Freeze the US copy: reads work, changes are refused, also when China forwards them.
	us.srv.ReadOnly = true
	us.rehandle()
	ada.do("GET", "/v1/me", nil, 200, nil)
	ada.do("POST", "/v1/push-tokens", map[string]any{"token": "ExponentPushToken[x]"}, 503, nil)
	viaCN := &client{t: t, e: cn, token: ada.token}
	viaCN.do("POST", "/v1/push-tokens", map[string]any{"token": "ExponentPushToken[x]"}, 503, nil)
	// China still signs people up: asking the US whether an address is taken is a read.
	cn.signup(t, "Cy", "cy@example.cn")
	(&client{t: t, e: cn}).do("POST", "/v1/auth/signup", map[string]any{"email": "ada@example.com", "password": "another horse battery", "name": "x", "accept_terms": true}, 422, nil)

	// Move the accounts.
	rep, err := migrate.Run(t.Context(), migrate.Options{SourcePG: us.pool.Config().ConnString(), TargetPG: cn.pool.Config().ConnString(), Parts: []string{"pg"}})
	if err != nil {
		t.Fatal(err)
	}
	if c := rep.Tables["public.users"]; c.Inserted != 1 {
		t.Fatalf("users moved: %+v", c)
	}

	// The US copy is gone; Ada's US session still works in China, writes included.
	us.api.Close()
	var me struct {
		User struct{ ID string } `json:"user"`
	}
	viaCN.do("GET", "/v1/me", nil, 200, &me)
	if me.User.ID != ada.id {
		t.Fatalf("China answered for %q", me.User.ID)
	}
	viaCN.do("POST", "/v1/push-tokens", map[string]any{"token": "ExponentPushToken[x]"}, 200, nil)
	// And signing in again lands on China's own account, not a forward to the US.
	var r authReply
	(&client{t: t, e: cn}).do("POST", "/v1/auth/signin", map[string]any{"email": "ada@example.com", "password": "correct horse battery"}, 200, &r)
	if r.User.ID != ada.id || len(r.Token) < 3 || r.Token[:3] != "cn." {
		t.Fatalf("sign-in after the move: %+v", r)
	}
}
