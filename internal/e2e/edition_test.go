package e2e

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/damonleelcx/ai-social-network/internal/billing"
	"github.com/damonleelcx/ai-social-network/internal/dating"
	"github.com/damonleelcx/ai-social-network/internal/edition"
	"github.com/damonleelcx/ai-social-network/internal/i18n"
)

// The China copy serves both editions from one database: the mini program gets Suki for finding
// company, and the Play, App Store, sideload and web apps get the global Suki. A client says
// which it is; an account keeps the edition it was made in, and an account from before
// editions were recorded is the China copy's own.
func TestOneServerTwoEditions(t *testing.T) {
	e := setup(t)
	e.srv.Region = "cn"
	e.rehandle()
	edition.AccountDefault = edition.China
	defer func() { edition.AccountDefault = edition.Global }()
	ctx := context.Background()

	clients := map[string]*client{}
	signupAs := func(email string, h http.Header) string {
		var r authReply
		c := &client{t: t, e: e, header: h, email: email}
		c.do("POST", "/v1/auth/signup", map[string]any{"email": email, "password": "correct horse battery", "name": "X", "accept_terms": true}, 201, &r)
		c.token, c.id = r.Token, r.User.ID
		c.verify()
		clients[email] = c
		return r.User.ID
	}
	stored := func(id string) string {
		var v *string
		if err := e.pool.QueryRow(ctx, `SELECT edition FROM users WHERE id=$1`, id).Scan(&v); err != nil {
			t.Fatal(err)
		}
		if v == nil {
			return "<null>"
		}
		return *v
	}
	play := http.Header{edition.Header: {"global"}}
	mini := http.Header{edition.Header: {"china"}}
	oldMini := http.Header{"Referer": {"https://servicewechat.com/wx123/7/page-frame.html"}}

	// New accounts take the edition of the app they were made in.
	playID := signupAs("play@example.com", play)
	miniID := signupAs("mini@example.com", mini)
	oldMiniID := signupAs("old-mini@example.com", oldMini) // a mini program released before the header
	webID := signupAs("web@example.com", nil)              // a browser that says nothing
	for id, want := range map[string]string{playID: "global", miniID: "china", oldMiniID: "china", webID: "global"} {
		if got := stored(id); got != want {
			t.Fatalf("account %s: edition %s, want %s", id, got, want)
		}
	}
	// An unknown value isn't trusted.
	oddID := signupAs("odd@example.com", http.Header{edition.Header: {"admin"}})
	if got := stored(oddID); got != "global" {
		t.Fatalf("an unknown edition header: %s", got)
	}
	// An account from before editions: the China copy's own.
	if _, err := e.pool.Exec(ctx, `UPDATE users SET edition=NULL WHERE id=$1`, miniID); err != nil {
		t.Fatal(err)
	}
	if edition.Of(ctx, e.pool, miniID) != edition.China || edition.Of(ctx, e.pool, playID) != edition.Global {
		t.Fatal("account editions")
	}

	// What Suki says is in the account's edition.
	const line = "Thanks! I added {credits} credits, so you have {balance} now."
	if i18n.TFor(edition.China, "en", line) == i18n.TFor(edition.Global, "en", line) {
		t.Fatal("the test needs a sentence the China edition words differently")
	}
	for id, ed := range map[string]edition.Edition{playID: edition.Global, miniID: edition.China} {
		if err := e.svc.PostFromSuki(ctx, id, line, "happy", nil, "edition-test"); err != nil {
			t.Fatal(err)
		}
		conv, err := dating.ConversationID(ctx, e.pool, id)
		if err != nil {
			t.Fatal(err)
		}
		ms, err := e.chats.AgentRecent(ctx, conv, 1)
		if err != nil || len(ms) == 0 {
			t.Fatalf("no message: %v", err)
		}
		if want := i18n.TFor(ed, "en", line); ms[len(ms)-1].Body != want {
			t.Fatalf("%s account got %q, want %q", ed, ms[len(ms)-1].Body, want)
		}
	}

	// Payments: each client is offered only its own store's.
	e.billing.Google = &billing.GooglePlay{PackageName: "space.herosagent.synagent"}
	var st billing.Status
	clients["play@example.com"].do("GET", "/v1/credits", nil, 200, &st)
	if !st.GoogleEnabled || st.WeChatEnabled || len(st.WeChatPackages) != 0 {
		t.Fatalf("the Play app's payments: %+v", st)
	}
	clients["old-mini@example.com"].do("GET", "/v1/credits", nil, 200, &st)
	if st.GoogleEnabled || st.PaymentsEnabled || len(st.GoogleProducts) != 0 || len(st.Packages) != 0 {
		t.Fatalf("the mini program's payments: %+v", st)
	}

	// Pages: the global ones unless the client says it is the mini program, which keeps its
	// edition from link to link.
	get := func(path string, h http.Header) string {
		req, _ := http.NewRequest("GET", e.api.URL+path, nil)
		for k, v := range h {
			req.Header[k] = v
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d", path, resp.StatusCode)
		}
		return string(b)
	}
	global, china := get("/legal/terms?lang=en", nil), get("/legal/terms?lang=en&edition=china", nil)
	if global == china || strings.Contains(global, "edition=china") || !strings.Contains(china, "edition=china") {
		t.Fatal("legal pages don't follow the edition")
	}
	if get("/legal/terms?lang=en", oldMini) != china {
		t.Fatal("the mini program's web view got the global terms")
	}
	if get("/legal/terms?lang=en", play) != global {
		t.Fatal("the Play app got the China terms")
	}
	home, homeCN := get("/", nil), get("/?edition=china", nil)
	if strings.Contains(home, "/landing/cn/") || !strings.Contains(homeCN, "/landing/cn/app.js") {
		t.Fatal("the home page doesn't follow the edition")
	}
	if js := get("/landing/cn/app.js", nil); js == get("/landing/app.js", nil) {
		t.Fatal("the China home page's script is the global one")
	}
	get("/landing/cn/scene.js", nil) // unchanged files are there under /landing/cn/ too
}
