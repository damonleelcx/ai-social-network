package relay

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/damonleelcx/ai-social-network/internal/mail"
	"github.com/damonleelcx/ai-social-network/internal/mail/mailtest"
)

const support = "support@heros-agent.space"

func withMail(t *testing.T, pass string) (*rig, *mailtest.Server) {
	t.Helper()
	r := newRig(t, nil)
	smtp := mailtest.Start(t, "mail.heros-agent.space", support, "right-password")
	r.srv.Mail = &mail.SMTP{Host: "mail.heros-agent.space", Port: 587, Addr: smtp.Addr, User: support, Pass: pass, From: support, ReplyTo: support,
		TLS: &tls.Config{RootCAs: smtp.Roots, MinVersion: tls.VersionTLS12}}
	return r, smtp
}

func mailBody(t *testing.T, m any) []byte {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestMailGoesOutAsSupportOnly(t *testing.T) {
	r, smtp := withMail(t, "right-password")
	// The China side's mailer, through the signing client.
	m := &Mailer{Client: r.client, URL: r.relay.URL + PathMail}
	id, err := m.Send(context.Background(), mail.Message{To: "ada@example.com", Subject: "Your code", Text: "123456", HTML: "<p>123456</p>", MessageID: "code-1"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(id, "code-1@heros-agent.space") {
		t.Fatalf("message id %q", id)
	}
	got := smtp.Messages()
	if len(got) != 1 {
		t.Fatalf("%d messages", len(got))
	}
	g := got[0]
	if g.User != support || g.From != support || len(g.To) != 1 || g.To[0] != "ada@example.com" {
		t.Fatalf("envelope: %+v", g)
	}
	if !strings.Contains(g.Data, "From: Suki <"+support+">") || !strings.Contains(g.Data, "123456") {
		t.Fatalf("message:\n%s", g.Data)
	}
	// A placeholder address of someone who signed in without one isn't sent at all.
	if _, err := m.Send(context.Background(), mail.Message{To: "wechat-x@external.invalid", Subject: "s", Text: "t"}); err != nil || len(smtp.Messages()) != 1 {
		t.Fatalf("placeholder: %v", err)
	}

	// Whatever the caller asks, it can't choose the sender, add headers, or mail a crowd.
	bad := []struct {
		name string
		body any
		want int
	}{
		{"a From", map[string]any{"to": []string{"a@example.com"}, "subject": "s", "text": "t", "from": "ceo@heros-agent.space"}, 400},
		{"too many recipients", map[string]any{"to": []string{"a@x.com", "b@x.com", "c@x.com", "d@x.com"}, "subject": "s", "text": "t"}, 400},
		{"no recipient", map[string]any{"to": []string{}, "subject": "s", "text": "t"}, 400},
		{"a named recipient", map[string]any{"to": []string{"Eve <eve@x.com>"}, "subject": "s", "text": "t"}, 400},
		{"header injection in the subject", map[string]any{"to": []string{"a@x.com"}, "subject": "hi\r\nBcc: all@x.com", "text": "t"}, 400},
		{"header injection in a recipient", map[string]any{"to": []string{"a@x.com\r\nBcc: all@x.com"}, "subject": "s", "text": "t"}, 400},
		{"an odd message id", map[string]any{"to": []string{"a@x.com"}, "subject": "s", "text": "t", "message_id": "x>\r\nBcc: y"}, 400},
		{"no text", map[string]any{"to": []string{"a@x.com"}, "subject": "s"}, 400},
	}
	for _, c := range bad {
		if resp, body := r.do(t, r.client, "POST", PathMail, "application/json", mailBody(t, c.body), nil); resp.StatusCode != c.want {
			t.Fatalf("%s: %d %s", c.name, resp.StatusCode, body)
		}
	}
	if n := len(smtp.Messages()); n != 1 {
		t.Fatalf("%d messages after refused requests", n)
	}
	// Unsigned, mail is refused like everything else.
	if resp, _ := r.do(t, &http.Client{}, "POST", PathMail, "application/json", mailBody(t, MailRequest{To: []string{"a@x.com"}, Subject: "s", Text: "t"}), nil); resp.StatusCode != 401 {
		t.Fatalf("unsigned mail: %d", resp.StatusCode)
	}
	// Up to three recipients, one message each.
	if resp, body := r.do(t, r.client, "POST", PathMail, "application/json", mailBody(t, MailRequest{To: []string{"a@x.com", "b@x.com"}, Subject: "s", Text: "t"}), nil); resp.StatusCode != 200 {
		t.Fatalf("two recipients: %d %s", resp.StatusCode, body)
	}
	if n := len(smtp.Messages()); n != 3 {
		t.Fatalf("%d messages", n)
	}
}

func TestMailFailures(t *testing.T) {
	// The wrong password: the mail server refuses, and the relay says so without detail.
	r, smtp := withMail(t, "wrong-password")
	resp, body := r.do(t, r.client, "POST", PathMail, "application/json", mailBody(t, MailRequest{To: []string{"a@x.com"}, Subject: "s", Text: "t"}), nil)
	if resp.StatusCode != 502 || strings.Contains(body, "a@x.com") {
		t.Fatalf("bad login: %d %q", resp.StatusCode, body)
	}
	if len(smtp.Messages()) != 0 {
		t.Fatal("sent without signing in")
	}
	// A certificate for another name gets no password.
	r2, smtp2 := withMail(t, "right-password")
	r2.srv.Mail.Host = "evil.example"
	if resp, _ := r2.do(t, r2.client, "POST", PathMail, "application/json", mailBody(t, MailRequest{To: []string{"a@x.com"}, Subject: "s", Text: "t"}), nil); resp.StatusCode != 502 || len(smtp2.Messages()) != 0 {
		t.Fatalf("wrong certificate name: %d", resp.StatusCode)
	}
	// No mail login on the relay: the route is off.
	r2.srv.Mail = nil
	if resp, _ := r2.do(t, r2.client, "POST", PathMail, "application/json", mailBody(t, MailRequest{To: []string{"a@x.com"}, Subject: "s", Text: "t"}), nil); resp.StatusCode != 503 {
		t.Fatalf("mail off: %d", resp.StatusCode)
	}
}
