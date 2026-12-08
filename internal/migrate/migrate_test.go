package migrate

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/damonleelcx/ai-social-network/internal/db"
	"github.com/damonleelcx/ai-social-network/internal/photostore"
)

// side is one copy: its database, its chat store and its photo directory.
type side struct {
	url    string
	pool   *pgxpool.Pool
	mongo  string
	mdb    *mongo.Database
	photos *photostore.Disk
}

func newSide(t *testing.T, name string) *side {
	t.Helper()
	ctx := context.Background()
	base := os.Getenv("SYN_TEST_DATABASE_URL")
	if base == "" {
		base = "postgres://syn@127.0.0.1:55870/syn?sslmode=disable"
	}
	mongoURL := os.Getenv("SYN_TEST_MONGO_URL")
	if mongoURL == "" {
		mongoURL = "mongodb://127.0.0.1:55871"
	}
	dbName := fmt.Sprintf("syn_migrate_%s_%d", name, os.Getpid())
	url, err := db.EnsureDatabase(ctx, base, dbName)
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("no test postgres: %v", err)
		}
		t.Skipf("no test postgres: %v", err)
	}
	pool, err := db.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, `DROP SCHEMA IF EXISTS hidden CASCADE; DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	mc, err := mongo.Connect(options.Client().ApplyURI(mongoURL).SetServerSelectionTimeout(3 * time.Second))
	if err == nil {
		err = mc.Ping(ctx, nil)
	}
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("no test mongo: %v", err)
		}
		t.Skipf("no test mongo: %v", err)
	}
	mdb := mc.Database(dbName)
	_ = mdb.Drop(ctx)
	t.Cleanup(func() { _ = mdb.Drop(context.Background()); _ = mc.Disconnect(context.Background()) })
	return &side{url: url, pool: pool, mongo: mongoURL, mdb: mdb, photos: &photostore.Disk{Dir: t.TempDir()}}
}

func (s *side) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := s.pool.Exec(context.Background(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func (s *side) one(t *testing.T, q string, args ...any) string {
	t.Helper()
	var v *string
	if err := s.pool.QueryRow(context.Background(), q, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if v == nil {
		return "<nil>"
	}
	return *v
}

const (
	ada   = "00000000-0000-0000-0000-00000000a0a0" // a US account
	bea   = "00000000-0000-0000-0000-00000000b0b0" // a US account whose address China already has
	chen  = "00000000-0000-0000-0000-00000000c0c0" // China's own account
	adaCv = "00000000-0000-0000-0000-0000000000a1"
	beaCv = "00000000-0000-0000-0000-0000000000b1"
	goal  = "00000000-0000-0000-0000-0000000000a2"
)

func TestMoveUSAccountsToChina(t *testing.T) {
	ctx := context.Background()
	us, cn := newSide(t, "us"), newSide(t, "cn")

	// China already has its own account, and its own notification with id 1.
	cn.exec(t, `INSERT INTO users (id, email, password_hash, name) VALUES ($1, 'Bea@Example.com', 'x', 'Chen')`, chen)
	cn.exec(t, `INSERT INTO notifications (user_id, kind, title) VALUES ($1, 'k', 'china note')`, chen)

	// The US copy: Ada (moves) and Bea (her address is taken in China, so she stays).
	us.exec(t, `INSERT INTO users (id, email, password_hash, name) VALUES ($1, 'ada@example.com', 'hash-a', 'Ada'), ($2, 'bea@example.com', 'hash-b', 'Bea')`, ada, bea)
	us.exec(t, `INSERT INTO sessions (id, user_id, expires_at) VALUES ('sess-ada', $1, now() + interval '30 days')`, ada)
	us.exec(t, `INSERT INTO external_identities (provider, subject, user_id) VALUES ('google', 'g-ada', $1)`, ada)
	us.exec(t, `INSERT INTO conversations (id, user_id) VALUES ($1, $2), ($3, $4)`, adaCv, ada, beaCv, bea)
	us.exec(t, `INSERT INTO notifications (user_id, kind, title) VALUES ($1, 'k', 'for ada'), ($2, 'k', 'for bea')`, ada, bea)
	us.exec(t, `INSERT INTO goals (id, user_id, title, objective, skill) VALUES ($1, $2, 't', 'o', 's')`, goal, ada)
	us.exec(t, `INSERT INTO events (user_id, goal_id, type) VALUES ($1, $2, 'a'), ($1, $2, 'b')`, ada, goal)
	us.exec(t, `INSERT INTO episode_summaries (goal_id, upto_event_id, summary) VALUES ($1, 2, 'up to b')`, goal)
	us.exec(t, `INSERT INTO credit_balances (user_id, balance) VALUES ($1, 120)`, ada)
	us.exec(t, `INSERT INTO credit_ledger (user_id, delta, reason, key) VALUES ($1, 120, 'purchase', 'purchase:google:1')`, ada)
	us.exec(t, `INSERT INTO profiles (user_id, display_name, languages) VALUES ($1, 'Ada', '{en,es}')`, ada)
	photo := []byte("jpeg bytes of ada")
	us.exec(t, `INSERT INTO photos (user_id, s3_key, mime, sha256) VALUES ($1, 'photos/ada/1.jpg', 'image/jpeg', $2)`, ada, sum(photo))
	us.exec(t, `INSERT INTO photos (user_id, s3_key, mime, sha256) VALUES ($1, 'photos/bea/1.jpg', 'image/jpeg', 'x')`, bea)
	us.exec(t, `INSERT INTO scene_images (key, scene, status) VALUES ('movie-sh', 'movie', 'ready')`)
	if err := us.photos.Put(ctx, "photos/ada/1.jpg", photo, "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	_ = us.photos.Put(ctx, "photos/bea/1.jpg", []byte("bea"), "image/jpeg")
	_ = us.photos.Put(ctx, "scenes/movie-sh.jpg", []byte("a cinema"), "image/jpeg")
	// Chats: Suki's thread for each, and the counter that numbers them.
	now := time.Now().UTC().Truncate(time.Millisecond)
	_, err := us.mdb.Collection("agent_messages").InsertMany(ctx, []any{
		bson.D{{Key: "thread", Value: adaCv}, {Key: "seq", Value: int64(1)}, {Key: "role", Value: "user"}, {Key: "body", Value: "hi"}, {Key: "created_at", Value: now}},
		bson.D{{Key: "thread", Value: beaCv}, {Key: "seq", Value: int64(1)}, {Key: "role", Value: "user"}, {Key: "body", Value: "hey"}, {Key: "created_at", Value: now}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := us.mdb.Collection("counters").InsertOne(ctx, bson.D{{Key: "_id", Value: "agent_messages:" + adaCv}, {Key: "seq", Value: int64(1)}}); err != nil {
		t.Fatal(err)
	}

	opts := func(dry bool, since time.Time) Options {
		return Options{SourcePG: us.url, TargetPG: cn.url, SourceMongo: us.mongo, TargetMongo: cn.mongo,
			SourceMongoDB: us.mdb.Name(), TargetMongoDB: cn.mdb.Name(), PhotosFrom: us.photos, PhotosTo: cn.photos, DryRun: dry, Since: since}
	}

	// A dry run counts exactly and writes nothing.
	rep, err := Run(ctx, opts(true, time.Time{}))
	if err != nil {
		t.Fatal(err)
	}
	if c := rep.Tables["public.users"]; c.Inserted != 1 || c.Skipped != 1 {
		t.Fatalf("dry run users: %+v", c)
	}
	if c := rep.Collection["agent_messages"]; c.Inserted != 1 || c.Skipped != 1 {
		t.Fatalf("dry run chats: %+v", c)
	}
	if rep.Photos.Inserted != 2 {
		t.Fatalf("dry run photos: %+v", rep.Photos)
	}
	if len(rep.Conflicts) != 1 || !strings.Contains(rep.Conflicts[0], bea) || strings.Contains(rep.Conflicts[0], "bea@example.com") {
		t.Fatalf("conflicts (masked, naming Bea): %v", rep.Conflicts)
	}
	if n := cn.one(t, `SELECT count(*)::text FROM users`); n != "1" {
		t.Fatalf("a dry run wrote users: %s", n)
	}
	if n, _ := cn.mdb.Collection("agent_messages").CountDocuments(ctx, bson.D{}); n != 0 {
		t.Fatalf("a dry run wrote chats: %d", n)
	}
	if _, err := cn.photos.Get(ctx, "photos/ada/1.jpg"); err == nil {
		t.Fatal("a dry run wrote a photo")
	}

	// The real thing.
	if rep, err = Run(ctx, opts(false, time.Time{})); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	rep.Print(&out)
	t.Log("\n" + out.String())
	if got := cn.one(t, `SELECT name FROM users WHERE id=$1`, ada); got != "Ada" {
		t.Fatalf("Ada in China: %s", got)
	}
	// Moved accounts are the global edition; China's own keep theirs.
	if got := cn.one(t, `SELECT edition FROM users WHERE id=$1`, ada); got != "global" {
		t.Fatalf("Ada's edition: %s", got)
	}
	if got := cn.one(t, `SELECT edition FROM users WHERE id=$1`, chen); got != "<nil>" {
		t.Fatalf("Chen's edition: %s", got)
	}
	if got := cn.one(t, `SELECT count(*)::text FROM users WHERE id=$1`, bea); got != "0" {
		t.Fatal("Bea moved although China has her address")
	}
	if got := cn.one(t, `SELECT count(*)::text FROM conversations WHERE user_id=$1`, bea); got != "0" {
		t.Fatal("Bea's conversation moved")
	}
	if got := cn.one(t, `SELECT user_id::text FROM sessions WHERE id='sess-ada'`); got != ada {
		t.Fatalf("Ada's session: %s", got)
	}
	if got := cn.one(t, `SELECT array_to_string(languages, ',') FROM profiles WHERE user_id=$1`, ada); got != "en,es" {
		t.Fatalf("an array column: %s", got)
	}
	// Numeric ids move clear of China's, and what points at them moves with them.
	if got := cn.one(t, `SELECT id::text FROM notifications WHERE user_id=$1`, ada); got != fmt.Sprint(IDOffset+1) {
		t.Fatalf("Ada's notification id: %s", got)
	}
	if got := cn.one(t, `SELECT id::text FROM notifications WHERE user_id=$1`, chen); got != "1" {
		t.Fatalf("China's own notification changed: %s", got)
	}
	if got := cn.one(t, `SELECT upto_event_id::text FROM episode_summaries`); got != fmt.Sprint(IDOffset+2) {
		t.Fatalf("summary points at %s", got)
	}
	// And China's next id comes after them, so newest is still highest.
	cn.exec(t, `INSERT INTO notifications (user_id, kind, title) VALUES ($1, 'k', 'after the move')`, chen)
	if got := cn.one(t, `SELECT (max(id) > $1)::text FROM notifications WHERE title='after the move'`, IDOffset+1); got != "true" {
		t.Fatal("the sequence wasn't moved past the moved ids")
	}
	if n, _ := cn.mdb.Collection("agent_messages").CountDocuments(ctx, bson.D{}); n != 1 {
		t.Fatalf("chats in China: %d (only Ada's)", n)
	}
	if n, _ := cn.mdb.Collection("counters").CountDocuments(ctx, bson.D{}); n != 1 {
		t.Fatalf("counters in China: %d", n)
	}
	if got, err := cn.photos.Get(ctx, "photos/ada/1.jpg"); err != nil || !bytes.Equal(got, photo) {
		t.Fatalf("Ada's photo: %v", err)
	}
	if _, err := cn.photos.Get(ctx, "photos/bea/1.jpg"); err == nil {
		t.Fatal("Bea's photo moved")
	}
	if _, err := cn.photos.Get(ctx, "scenes/movie-sh.jpg"); err != nil {
		t.Fatalf("a plan picture: %v", err)
	}

	// Again: nothing changes.
	if rep, err = Run(ctx, opts(false, time.Time{})); err != nil {
		t.Fatal(err)
	}
	for name, c := range rep.Tables {
		if c.Inserted+c.Updated+c.Orphan > 0 {
			t.Fatalf("a second run changed %s: %+v", name, c)
		}
	}
	if c := rep.Collection["agent_messages"]; c.Inserted+c.Updated > 0 {
		t.Fatalf("a second run changed chats: %+v", c)
	}
	if rep.Photos.Inserted+rep.Photos.Updated > 0 {
		t.Fatalf("a second run copied photos: %+v", rep.Photos)
	}
	if rep, err = Verify(ctx, opts(false, time.Time{})); err != nil || !rep.Clean() {
		var b bytes.Buffer
		if rep != nil {
			rep.Print(&b)
		}
		t.Fatalf("verify after a copy: %v\n%s", err, b.String())
	}

	// The US keeps changing until it's frozen: the final delta picks that up.
	cut := time.Now()
	us.exec(t, `UPDATE users SET name='Ada L', updated_at=now() WHERE id=$1`, ada)
	us.exec(t, `INSERT INTO notifications (user_id, kind, title) VALUES ($1, 'k', 'late')`, ada)
	if _, err := us.mdb.Collection("agent_messages").InsertOne(ctx, bson.D{{Key: "thread", Value: adaCv}, {Key: "seq", Value: int64(2)}, {Key: "role", Value: "assistant"}, {Key: "body", Value: "hello Ada"}, {Key: "created_at", Value: time.Now().UTC()}}); err != nil {
		t.Fatal(err)
	}
	if rep, err := Verify(ctx, opts(false, time.Time{})); err != nil || rep.Clean() {
		t.Fatalf("verify should see the US change: %v", err)
	}
	if rep, err = Run(ctx, opts(false, cut)); err != nil {
		t.Fatal(err)
	}
	if c := rep.Tables["public.users"]; c.Source != 1 || c.Updated != 1 {
		t.Fatalf("delta users: %+v", c)
	}
	if c := rep.Tables["public.notifications"]; c.Inserted != 1 {
		t.Fatalf("delta notifications: %+v", c)
	}
	if c := rep.Collection["agent_messages"]; c.Source != 1 || c.Inserted != 1 {
		t.Fatalf("delta chats: %+v", c)
	}
	if got := cn.one(t, `SELECT name FROM users WHERE id=$1`, ada); got != "Ada L" {
		t.Fatalf("delta name: %s", got)
	}
	if rep, err = Verify(ctx, opts(false, time.Time{})); err != nil || !rep.Clean() {
		t.Fatalf("verify after the delta: %v", err)
	}
}

func TestRefusesASourceAheadOfTheTarget(t *testing.T) {
	us, cn := newSide(t, "us2"), newSide(t, "cn2")
	us.exec(t, `INSERT INTO schema_migrations (name) VALUES ('9999_future.sql')`)
	_, err := Run(context.Background(), Options{SourcePG: us.url, TargetPG: cn.url, Parts: []string{"pg"}, DryRun: true})
	if err == nil || !strings.Contains(err.Error(), "9999_future.sql") {
		t.Fatalf("got %v", err)
	}
}
