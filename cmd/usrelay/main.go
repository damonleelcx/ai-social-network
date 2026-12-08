// usrelay: the US side of the China copy. It makes the few calls mainland China can't
// (Google's sign-in keys, the Play service account's token exchange, Play purchase lookups,
// Expo push) for requests signed by the China server, and nothing else. No database, no state
// beyond a replay cache. See internal/relay and docs/play-china-relay.md.
//
//	SYN_RELAY_SECRET        shared with the China copy, at least 32 characters (required)
//	SYN_RELAY_ADDR          listen address, default :8080
//	SYN_RELAY_PLAY_PACKAGE  the one Android package whose purchases may be looked up,
//	                        default space.herosagent.synagent
//	SYN_RELAY_MAX_SKEW      how stale a signed request may be, default 60s
//
// Mail (the /mail/send route; off without a password):
//
//	SYN_RELAY_SMTP_PASSWORD the mail login's password (from the mail server's own secret)
//	SYN_RELAY_SMTP_USER     the login, and the only From address, default support@heros-agent.space
//	SYN_RELAY_SMTP_ADDR     where to dial, default mail.heros.svc.cluster.local:587
//	SYN_RELAY_SMTP_HOST     the name the server's certificate is for, default mail.heros-agent.space
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/damonleelcx/ai-social-network/internal/mail"
	"github.com/damonleelcx/ai-social-network/internal/relay"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	skew := time.Minute
	if v := os.Getenv("SYN_RELAY_MAX_SKEW"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return err
		}
		skew = d
	}
	pkg := os.Getenv("SYN_RELAY_PLAY_PACKAGE")
	if pkg == "" {
		pkg = "space.herosagent.synagent"
	}
	srv, err := relay.NewServer(os.Getenv("SYN_RELAY_SECRET"), pkg, skew)
	if err != nil {
		return err
	}
	if pass := os.Getenv("SYN_RELAY_SMTP_PASSWORD"); pass != "" {
		user := envOr("SYN_RELAY_SMTP_USER", "support@heros-agent.space")
		// STARTTLS with the certificate checked against its public name, then AUTH; the login
		// sends only as itself.
		srv.Mail = &mail.SMTP{Host: envOr("SYN_RELAY_SMTP_HOST", "mail.heros-agent.space"), Port: 587,
			Addr: envOr("SYN_RELAY_SMTP_ADDR", "mail.heros.svc.cluster.local:587"), User: user, Pass: pass, From: user, ReplyTo: user}
		slog.Info("relay mail on", "from", user)
	} else {
		slog.Warn("relay mail off: no SYN_RELAY_SMTP_PASSWORD")
	}
	addr := os.Getenv("SYN_RELAY_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	h := &http.Server{Addr: addr, Handler: srv.Handler(), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = h.Shutdown(c)
	}()
	slog.Info("relay listening", "addr", addr, "package", pkg)
	if err := h.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
