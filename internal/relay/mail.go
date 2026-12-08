package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	netmail "net/mail"
	"strings"
	"time"

	"github.com/damonleelcx/ai-social-network/internal/mail"
)

// PathMail is the relay's fourth call: hand one email to the AWS cluster's mail server, which
// the China copy can't use directly (it signs in as the support address over the cluster network).
const PathMail = "/mail/send"

// MaxRecipients bounds one request. The app sends each email to one person.
const MaxRecipients = 3

// MailRequest is what the China copy sends. There is no From: the relay always sends as the one
// address its mail login belongs to.
type MailRequest struct {
	To        []string `json:"to"`
	Subject   string   `json:"subject"`
	Text      string   `json:"text"`
	HTML      string   `json:"html,omitempty"`
	MessageID string   `json:"message_id,omitempty"`
}

func (m *MailRequest) check() error {
	if len(m.To) == 0 || len(m.To) > MaxRecipients {
		return fmt.Errorf("between 1 and %d recipients", MaxRecipients)
	}
	for _, to := range m.To {
		a, err := netmail.ParseAddress(to)
		if err != nil || a.Name != "" || a.Address != to || strings.ContainsAny(to, "\r\n") {
			return errors.New("a recipient isn't a plain address")
		}
	}
	if m.Subject == "" || len(m.Subject) > 300 || strings.ContainsAny(m.Subject, "\r\n") {
		return errors.New("a subject of one line, up to 300 bytes")
	}
	if m.Text == "" {
		return errors.New("no text")
	}
	for _, r := range m.MessageID {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return errors.New("a message id of letters, digits, '-', '_' and '.'")
		}
	}
	if len(m.MessageID) > 128 {
		return errors.New("message id too long")
	}
	return nil
}

// sendMail serves PathMail: one message per recipient, through the configured mail server.
func (s *Server) sendMail(w http.ResponseWriter, body []byte) (int, string) {
	if s.Mail == nil {
		return http.StatusServiceUnavailable, "mail isn't configured on the relay"
	}
	var m MailRequest
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return http.StatusBadRequest, "not a mail request"
	}
	if err := m.check(); err != nil {
		return http.StatusBadRequest, err.Error()
	}
	ids := make([]string, 0, len(m.To))
	for _, to := range m.To {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		id, err := s.Mail.Send(ctx, mail.Message{To: to, Subject: m.Subject, Text: m.Text, HTML: m.HTML, MessageID: m.MessageID})
		cancel()
		if err != nil {
			// The mail server's answer can hold the address; the log gets only that it failed.
			return http.StatusBadGateway, "the mail server refused it"
		}
		ids = append(ids, id)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"message_ids": ids})
	return http.StatusOK, ""
}

// Mailer sends the China copy's email through the relay (mail.Mailer).
type Mailer struct {
	Client *http.Client // the relay's signing client
	URL    string       // the relay's mail endpoint
}

func (m *Mailer) Enabled() bool { return true }

func (m *Mailer) Send(ctx context.Context, msg mail.Message) (string, error) {
	// Someone who signed in through a service that gives no address has a placeholder.
	if strings.HasSuffix(msg.To, ".invalid") {
		return "", nil
	}
	b, err := json.Marshal(MailRequest{To: []string{msg.To}, Subject: msg.Subject, Text: msg.Text, HTML: msg.HTML, MessageID: msg.MessageID})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.URL, bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := m.Client.Do(req)
	if err != nil {
		return "", fmt.Errorf("mail relay: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("mail relay: status %d", resp.StatusCode)
	}
	var out struct {
		IDs []string `json:"message_ids"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.IDs) != 1 {
		return "", errors.New("mail relay: unreadable answer")
	}
	return out.IDs[0], nil
}
