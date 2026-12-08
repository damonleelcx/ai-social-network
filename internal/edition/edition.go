// Package edition says which Suki someone gets. One server, one database, two editions:
//
//   - global: Suki the matchmaker, as in the Play, App Store, sideload and web apps;
//   - china: Suki for finding company, as the WeChat mini program shows her.
//
// An account has an edition (users.edition), set when it is made and kept: it decides Suki's
// persona, what the server writes to that person (messages, notifications, email) and how.
// A request has a client edition: what the app or mini program says it is, which decides the
// pages it is shown (legal, landing), how it may pay, and which edition a new account gets.
package edition

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5"
)

type Edition string

const (
	Global Edition = "global"
	China  Edition = "china"
)

// Header and Param are how a client says which edition it is. Each client build sets one.
const (
	Header = "X-Suki-Edition"
	Param  = "edition"
)

// AccountDefault is the edition of an account made before editions were recorded
// (users.edition is NULL): China on the China copy, whose accounts came from the mini program.
var AccountDefault = Global

// Parse accepts exactly "global" or "china".
func Parse(s string) (Edition, bool) {
	switch Edition(strings.ToLower(strings.TrimSpace(s))) {
	case Global:
		return Global, true
	case China:
		return China, true
	}
	return "", false
}

// FromRequest is the client edition of a request: the header, else the query parameter, else
// China for a request WeChat itself marks as coming from a mini program (its fixed Referer)
// or its in-app browser, else global. An unknown value is ignored rather than trusted.
func FromRequest(r *http.Request) Edition {
	if e, ok := Parse(r.Header.Get(Header)); ok {
		return e
	}
	if e, ok := Parse(r.URL.Query().Get(Param)); ok {
		return e
	}
	if ref, err := url.Parse(r.Referer()); err == nil && ref.Host == "servicewechat.com" {
		return China
	}
	if strings.Contains(r.UserAgent(), "MicroMessenger") {
		return China
	}
	return Global
}

type ctxClient struct{}

// WithClient records a request's client edition.
func WithClient(ctx context.Context, e Edition) context.Context {
	return context.WithValue(ctx, ctxClient{}, e)
}

// Client is the client edition recorded on ctx; global if none was.
func Client(ctx context.Context) Edition {
	if e, ok := ctx.Value(ctxClient{}).(Edition); ok {
		return e
	}
	return Global
}

// Stored is what an account's edition column holds; NULL means AccountDefault.
func Stored(v *string) Edition {
	if v != nil {
		if e, ok := Parse(*v); ok {
			return e
		}
	}
	return AccountDefault
}

type queryer interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Of is an account's edition. Someone unknown (or a failed lookup) gets AccountDefault.
func Of(ctx context.Context, q queryer, userID string) Edition {
	var v *string
	if err := q.QueryRow(ctx, `SELECT edition FROM users WHERE id=$1`, userID).Scan(&v); err != nil {
		return AccountDefault
	}
	return Stored(v)
}
