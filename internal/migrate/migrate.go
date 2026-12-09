package migrate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jackc/pgx/v5"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/damonleelcx/ai-social-network/internal/photostore"
)

// Options say what to move, from where, to where.
type Options struct {
	SourcePG, TargetPG       string
	SourceMongo, TargetMongo string
	SourceMongoDB            string
	TargetMongoDB            string
	// Photos: Source is any store (the US bucket); Target is the China copy's photo directory
	// or a local copy of it to rsync up.
	PhotosFrom photostore.Store
	PhotosTo   photostore.Store
	// DryRun writes nothing: Postgres runs in a transaction that is rolled back.
	DryRun bool
	// Since limits the copy to what changed at or after it (a final delta before cutover).
	Since time.Time
	Skip  []string
	// Parts limits the run: any of "pg", "mongo", "photos". Empty is all three.
	Parts []string
	Log   io.Writer
}

func (o *Options) part(p string) bool {
	if len(o.Parts) == 0 {
		return true
	}
	for _, x := range o.Parts {
		if x == p {
			return true
		}
	}
	return false
}

// Counts is one table's, collection's or the photos' tally.
type Counts struct {
	Source    int `json:"source"`
	Inserted  int `json:"inserted"`
	Updated   int `json:"updated"`
	Unchanged int `json:"unchanged"`
	Skipped   int `json:"skipped"`  // belongs to an account that isn't moving
	Conflict  int `json:"conflict"` // a unique value is already taken in China
	Orphan    int `json:"orphan"`   // its parent isn't in China
	// Verify only.
	Matched int `json:"matched,omitempty"`
	Differ  int `json:"differ,omitempty"`
	Missing int `json:"missing,omitempty"`
}

// Report is what a run found and did.
type Report struct {
	DryRun     bool               `json:"dry_run"`
	Since      *time.Time         `json:"since,omitempty"`
	Tables     map[string]*Counts `json:"tables"`
	Collection map[string]*Counts `json:"collections"`
	Photos     *Counts            `json:"photos,omitempty"`
	// Accounts not moved: an address or sign-in already taken by a China account.
	Conflicts []string `json:"conflicts"`
	Notes     []string `json:"notes"`
}

func newReport(o *Options) *Report {
	r := &Report{DryRun: o.DryRun, Tables: map[string]*Counts{}, Collection: map[string]*Counts{}}
	if !o.Since.IsZero() {
		s := o.Since
		r.Since = &s
	}
	return r
}

func (o *Options) logf(format string, a ...any) {
	if o.Log != nil {
		fmt.Fprintf(o.Log, format+"\n", a...)
	}
}

// mask keeps an address recognisable to its owner's support person without printing it.
func mask(email string) string {
	local, domain, ok := strings.Cut(email, "@")
	if !ok || local == "" {
		return "***"
	}
	return local[:1] + "***@" + domain
}

// conflictingUsers are US accounts whose address or Google/WeChat sign-in a China account
// already has. The rule: the China account keeps it, and the US account doesn't move (with
// everything that belongs to it), so no one is merged into someone else's account by guesswork.
// A person sorts it out with support; the report says who.
func conflictingUsers(ctx context.Context, src, dst *pgx.Conn) (map[string]bool, []string, error) {
	skip := map[string]bool{}
	var notes []string
	rows, err := src.Query(ctx, `SELECT id::text, lower(email) FROM users WHERE deleted_at IS NULL`)
	if err != nil {
		return nil, nil, err
	}
	byEmail := map[string]string{}
	var emails []string
	for rows.Next() {
		var id, email string
		if err := rows.Scan(&id, &email); err != nil {
			rows.Close()
			return nil, nil, err
		}
		byEmail[email] = id
		emails = append(emails, email)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows, err = dst.Query(ctx, `SELECT id::text, lower(email) FROM users WHERE deleted_at IS NULL AND lower(email) = ANY($1)`, emails)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var id, email string
		if err := rows.Scan(&id, &email); err != nil {
			rows.Close()
			return nil, nil, err
		}
		if us := byEmail[email]; us != id {
			skip[us] = true
			notes = append(notes, fmt.Sprintf("user %s (%s): the address belongs to China account %s", us, mask(email), id))
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	type ident struct{ user, provider, subject string }
	var ids []ident
	rows, err = src.Query(ctx, `SELECT user_id::text, provider, subject FROM external_identities`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var i ident
		if err := rows.Scan(&i.user, &i.provider, &i.subject); err != nil {
			rows.Close()
			return nil, nil, err
		}
		ids = append(ids, i)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	for _, i := range ids {
		var other string
		err := dst.QueryRow(ctx, `SELECT user_id::text FROM external_identities WHERE provider=$1 AND subject=$2`, i.provider, i.subject).Scan(&other)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if other != i.user {
			skip[i.user] = true
			notes = append(notes, fmt.Sprintf("user %s: their %s sign-in belongs to China account %s", i.user, i.provider, other))
		}
	}
	sort.Strings(notes)
	return skip, notes, nil
}

func connect(ctx context.Context, url string) (*pgx.Conn, error) {
	c, err := pgx.Connect(ctx, url)
	if err != nil {
		return nil, err
	}
	if err := session(ctx, c); err != nil {
		_ = c.Close(ctx)
		return nil, err
	}
	return c, nil
}

// Run copies. Postgres first, in one transaction; then the chat store and the photos of the
// accounts that moved. A dry run rolls Postgres back and writes nothing anywhere.
func Run(ctx context.Context, o Options) (*Report, error) {
	rep := newReport(&o)
	src, err := connect(ctx, o.SourcePG)
	if err != nil {
		return nil, fmt.Errorf("source postgres: %w", err)
	}
	defer src.Close(context.Background())
	dst, err := connect(ctx, o.TargetPG)
	if err != nil {
		return nil, fmt.Errorf("target postgres: %w", err)
	}
	defer dst.Close(context.Background())
	cat, notes, err := buildCatalog(ctx, src, dst, append(append([]string{}, DefaultSkip...), o.Skip...))
	if err != nil {
		return nil, err
	}
	rep.Notes = notes
	tables, err := cat.order()
	if err != nil {
		return nil, err
	}
	skipUsers, conflicts, err := conflictingUsers(ctx, src, dst)
	if err != nil {
		return nil, err
	}
	rep.Conflicts = conflicts
	// A consistent read of the source, whatever the app does meanwhile.
	stx, err := src.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer stx.Rollback(context.Background())
	tx, err := dst.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.Background())

	if o.part("pg") {
		if err := copyTables(ctx, &o, stx.Conn(), tx, tables, skipUsers, rep); err != nil {
			return nil, err
		}
	}
	var owners map[string]bool
	if o.part("mongo") {
		if owners, err = threadOwners(ctx, tx, cat); err != nil {
			return nil, err
		}
	}
	var keys []photoKey
	if o.part("photos") {
		if keys, err = photoKeys(ctx, stx.Conn(), skipUsers, o.Since); err != nil {
			return nil, err
		}
	}
	if o.DryRun {
		_ = tx.Rollback(ctx)
	} else {
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		if o.part("pg") {
			if err := bumpSequences(ctx, dst, cat); err != nil {
				return nil, err
			}
		}
	}
	if o.part("mongo") {
		if err := copyMongo(ctx, &o, owners, rep, false); err != nil {
			return nil, err
		}
	}
	if o.part("photos") {
		if err := copyPhotos(ctx, &o, keys, rep, false); err != nil {
			return nil, err
		}
	}
	return rep, nil
}

func copyTables(ctx context.Context, o *Options, src *pgx.Conn, tx pgx.Tx, tables []*table, skipUsers map[string]bool, rep *Report) error {
	type pending struct {
		t   *table
		q   string
		row row
	}
	var retry []pending
	for _, t := range tables {
		rows, err := readRows(ctx, src, t, o.Since)
		if err != nil {
			return err
		}
		c := &Counts{Source: len(rows)}
		rep.Tables[t.name] = c
		q := t.upsertSQL()
		for _, r := range rows {
			keep, err := t.transform(r, skipUsers)
			if err != nil {
				return err
			}
			if !keep {
				c.Skipped++
				continue
			}
			res, _, err := put(ctx, tx, q, r)
			if err != nil {
				return fmt.Errorf("%s: %w", t.name, err)
			}
			if res == orphan {
				retry = append(retry, pending{t, q, r})
				continue
			}
			tally(c, res)
		}
		o.logf("%-34s %6d rows", t.name, len(rows))
	}
	// Rows that came before their parent (a table pointing at itself), or whose parent was
	// refused: try again until nothing more goes in.
	for len(retry) > 0 {
		var next []pending
		for _, p := range retry {
			res, _, err := put(ctx, tx, p.q, p.row)
			if err != nil {
				return fmt.Errorf("%s: %w", p.t.name, err)
			}
			if res == orphan {
				next = append(next, p)
				continue
			}
			tally(rep.Tables[p.t.name], res)
		}
		if len(next) == len(retry) {
			for _, p := range next {
				rep.Tables[p.t.name].Orphan++
			}
			break
		}
		retry = next
	}
	return nil
}

func tally(c *Counts, res outcome) {
	switch res {
	case inserted:
		c.Inserted++
	case updated:
		c.Updated++
	case unchanged:
		c.Unchanged++
	case conflict:
		c.Conflict++
	case orphan:
		c.Orphan++
	}
}

// bumpSequences moves each id sequence past the moved rows, so ids keep growing with time.
func bumpSequences(ctx context.Context, c *pgx.Conn, cat *catalog) error {
	for name, col := range cat.serial {
		if cat.tables[name] == nil {
			continue
		}
		var seq *string
		if err := c.QueryRow(ctx, `SELECT pg_get_serial_sequence($1, $2)`, quote(name), col).Scan(&seq); err != nil || seq == nil {
			continue
		}
		if _, err := c.Exec(ctx, fmt.Sprintf(`SELECT setval($1, m) FROM (SELECT max(%s) AS m FROM %s) x
			WHERE m IS NOT NULL AND m > (SELECT last_value FROM %s)`, qcol(col), quote(name), *seq), *seq); err != nil {
			return fmt.Errorf("sequence of %s: %w", name, err)
		}
	}
	return nil
}

// ── MongoDB ────────────────────────────────────────────────────────────────

// threadOwners are the rows a chat thread can belong to, as the target has them now.
func threadOwners(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, cat *catalog) (map[string]bool, error) {
	var parts []string
	for _, t := range []string{"public.conversations", "public.matches", "public.buddy_requests"} {
		if cat.tables[t] != nil {
			parts = append(parts, "SELECT id::text FROM "+quote(t))
		}
	}
	out := map[string]bool{}
	if len(parts) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, strings.Join(parts, " UNION ALL "))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// threadOf is the thread a message or a counter belongs to, without its "group:" kind.
func threadOf(coll string, doc bson.Raw) (string, bool) {
	var t string
	if v, err := doc.LookupErr("thread"); err == nil {
		t, _ = v.StringValueOK()
	} else if coll == "counters" {
		id, _ := doc.Lookup("_id").StringValueOK()
		_, t, _ = strings.Cut(id, ":")
	}
	if t == "" {
		return "", false
	}
	return strings.TrimPrefix(t, "group:"), true
}

func mongoDBs(ctx context.Context, o *Options) (*mongo.Database, *mongo.Database, func(), error) {
	sc, err := mongo.Connect(options.Client().ApplyURI(o.SourceMongo).SetServerSelectionTimeout(10 * time.Second))
	if err != nil {
		return nil, nil, nil, err
	}
	tc, err := mongo.Connect(options.Client().ApplyURI(o.TargetMongo).SetServerSelectionTimeout(10 * time.Second))
	if err != nil {
		_ = sc.Disconnect(ctx)
		return nil, nil, nil, err
	}
	done := func() { _ = sc.Disconnect(context.Background()); _ = tc.Disconnect(context.Background()) }
	if err := sc.Ping(ctx, nil); err != nil {
		done()
		return nil, nil, nil, fmt.Errorf("source mongo: %w", err)
	}
	if err := tc.Ping(ctx, nil); err != nil {
		done()
		return nil, nil, nil, fmt.Errorf("target mongo: %w", err)
	}
	return sc.Database(o.SourceMongoDB), tc.Database(o.TargetMongoDB), done, nil
}

// copyMongo copies (or, verifying, compares) every message whose thread belongs to a row the
// target holds. Documents keep their _id; an existing one is replaced only if it differs.
func copyMongo(ctx context.Context, o *Options, owners map[string]bool, rep *Report, verify bool) error {
	sdb, tdb, done, err := mongoDBs(ctx, o)
	if err != nil {
		return err
	}
	defer done()
	names, err := sdb.ListCollectionNames(ctx, bson.D{})
	if err != nil {
		return err
	}
	sort.Strings(names)
	for _, name := range names {
		if strings.HasPrefix(name, "system.") {
			continue
		}
		c := &Counts{}
		rep.Collection[name] = c
		filter := bson.D{}
		if !o.Since.IsZero() && !verify {
			filter = bson.D{{Key: "$or", Value: bson.A{
				bson.D{{Key: "created_at", Value: bson.D{{Key: "$gte", Value: o.Since}}}},
				bson.D{{Key: "read_at", Value: bson.D{{Key: "$gte", Value: o.Since}}}},
				bson.D{{Key: "created_at", Value: bson.D{{Key: "$exists", Value: false}}}},
			}}}
		}
		cur, err := sdb.Collection(name).Find(ctx, filter)
		if err != nil {
			return err
		}
		tcoll := tdb.Collection(name)
		for cur.Next(ctx) {
			doc := append(bson.Raw(nil), cur.Current...)
			c.Source++
			if t, ok := threadOf(name, doc); !ok || !owners[t] {
				c.Skipped++
				continue
			}
			id := doc.Lookup("_id")
			var have bson.Raw
			err := tcoll.FindOne(ctx, bson.D{{Key: "_id", Value: id}}).Decode(&have)
			switch {
			case errors.Is(err, mongo.ErrNoDocuments):
				if verify {
					c.Missing++
					continue
				}
				c.Inserted++
			case err != nil:
				cur.Close(ctx)
				return fmt.Errorf("%s: %w", name, err)
			case bytes.Equal(have, doc):
				if verify {
					c.Matched++
				} else {
					c.Unchanged++
				}
				continue
			default:
				if verify {
					c.Differ++
					continue
				}
				c.Updated++
			}
			if o.DryRun || verify {
				continue
			}
			if _, err := tcoll.ReplaceOne(ctx, bson.D{{Key: "_id", Value: id}}, doc, options.Replace().SetUpsert(true)); err != nil {
				cur.Close(ctx)
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		if err := cur.Err(); err != nil {
			cur.Close(ctx)
			return err
		}
		cur.Close(ctx)
		o.logf("%-34s %6d documents", "mongo."+name, c.Source)
	}
	return nil
}

// ── Photos ─────────────────────────────────────────────────────────────────

type photoKey struct{ key, sha string }

// photoKeys are the files the moved rows point at: profile photos, and pictures of plans.
func photoKeys(ctx context.Context, src *pgx.Conn, skipUsers map[string]bool, since time.Time) ([]photoKey, error) {
	var out []photoKey
	q := `SELECT s3_key, sha256, user_id::text FROM photos`
	var args []any
	if !since.IsZero() {
		q += ` WHERE created_at >= $1`
		args = append(args, since)
	}
	rows, err := src.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var k photoKey
		var user string
		if err := rows.Scan(&k.key, &k.sha, &user); err != nil {
			rows.Close()
			return nil, err
		}
		if !skipUsers[user] {
			out = append(out, k)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	q = `SELECT key FROM scene_images WHERE status='ready'`
	args = nil
	if !since.IsZero() {
		q += ` AND updated_at >= $1`
		args = append(args, since)
	}
	rows, err = src.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		// The key internal/scenes stores a picture under.
		out = append(out, photoKey{key: "scenes/" + k + ".jpg"})
	}
	return out, rows.Err()
}

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// copyPhotos copies each file the target doesn't have with the same bytes. A file already
// there whose hash matches the row's is left without fetching the source.
func copyPhotos(ctx context.Context, o *Options, keys []photoKey, rep *Report, verify bool) error {
	if o.PhotosFrom == nil || o.PhotosTo == nil {
		rep.Notes = append(rep.Notes, "photos: no source or target given, not copied")
		return nil
	}
	c := &Counts{Source: len(keys)}
	rep.Photos = c
	for i, k := range keys {
		have, err := o.PhotosTo.Get(ctx, k.key)
		exists := err == nil
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("target photo %s: %w", k.key, err)
		}
		if exists && k.sha != "" && sum(have) == k.sha && !verify {
			c.Unchanged++
			continue
		}
		data, err := o.PhotosFrom.Get(ctx, k.key)
		if err != nil {
			// A photo row without its file in the US: nothing to copy.
			c.Orphan++
			continue
		}
		switch {
		case exists && bytes.Equal(have, data):
			if verify {
				c.Matched++
			} else {
				c.Unchanged++
			}
			continue
		case verify && exists:
			c.Differ++
			continue
		case verify:
			c.Missing++
			continue
		case exists:
			c.Updated++
		default:
			c.Inserted++
		}
		if !o.DryRun {
			if err := o.PhotosTo.Put(ctx, k.key, data, "image/jpeg"); err != nil {
				return fmt.Errorf("target photo %s: %w", k.key, err)
			}
		}
		if (i+1)%200 == 0 {
			o.logf("photos %d/%d", i+1, len(keys))
		}
	}
	o.logf("%-34s %6d files", "photos", len(keys))
	return nil
}

// ── Verify ─────────────────────────────────────────────────────────────────

// Verify compares the source with the target row by row, document by document and file by
// file: everything a run would move should be there, and the same. It writes nothing.
func Verify(ctx context.Context, o Options) (*Report, error) {
	o.Since = time.Time{}
	rep := newReport(&o)
	src, err := connect(ctx, o.SourcePG)
	if err != nil {
		return nil, fmt.Errorf("source postgres: %w", err)
	}
	defer src.Close(context.Background())
	dst, err := connect(ctx, o.TargetPG)
	if err != nil {
		return nil, fmt.Errorf("target postgres: %w", err)
	}
	defer dst.Close(context.Background())
	cat, notes, err := buildCatalog(ctx, src, dst, append(append([]string{}, DefaultSkip...), o.Skip...))
	if err != nil {
		return nil, err
	}
	rep.Notes = notes
	tables, err := cat.order()
	if err != nil {
		return nil, err
	}
	skipUsers, conflicts, err := conflictingUsers(ctx, src, dst)
	if err != nil {
		return nil, err
	}
	rep.Conflicts = conflicts
	if o.part("pg") {
		for _, t := range tables {
			srows, err := readRows(ctx, src, t, time.Time{})
			if err != nil {
				return nil, err
			}
			trows, err := readRows(ctx, dst, t, time.Time{})
			if err != nil {
				return nil, err
			}
			have := make(map[string]string, len(trows))
			for _, r := range trows {
				have[t.key(r)] = rowSum(r)
			}
			c := &Counts{Source: len(srows)}
			rep.Tables[t.name] = c
			for _, r := range srows {
				keep, err := t.transform(r, skipUsers)
				if err != nil {
					return nil, err
				}
				if !keep {
					c.Skipped++
					continue
				}
				got, ok := have[t.key(r)]
				switch {
				case !ok:
					c.Missing++
				case got == rowSum(r):
					c.Matched++
				case !t.userOwned:
					// A shared row China already had its own version of.
					c.Unchanged++
				default:
					c.Differ++
				}
			}
		}
	}
	if o.part("mongo") {
		owners, err := threadOwners(ctx, dst, cat)
		if err != nil {
			return nil, err
		}
		if err := copyMongo(ctx, &o, owners, rep, true); err != nil {
			return nil, err
		}
	}
	if o.part("photos") {
		keys, err := photoKeys(ctx, src, skipUsers, time.Time{})
		if err != nil {
			return nil, err
		}
		if err := copyPhotos(ctx, &o, keys, rep, true); err != nil {
			return nil, err
		}
	}
	return rep, nil
}

func rowSum(r row) string {
	h := sha256.New()
	for _, v := range r {
		if v == nil {
			h.Write([]byte{0})
		} else {
			h.Write([]byte{1})
			h.Write([]byte(*v))
		}
		h.Write([]byte{0xff})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Clean says whether a verify found everything moved and equal.
func (r *Report) Clean() bool {
	for _, c := range r.Tables {
		if c.Missing > 0 || c.Differ > 0 {
			return false
		}
	}
	for _, c := range r.Collection {
		if c.Missing > 0 || c.Differ > 0 {
			return false
		}
	}
	return r.Photos == nil || (r.Photos.Missing == 0 && r.Photos.Differ == 0)
}

// Print writes the report as a table.
func (r *Report) Print(w io.Writer) {
	mode := "COPIED"
	if r.DryRun {
		mode = "DRY RUN (nothing written)"
	}
	if r.Since != nil {
		mode += " since " + r.Since.UTC().Format(time.RFC3339)
	}
	fmt.Fprintln(w, mode)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "what\tsource\tinserted\tupdated\tunchanged\tskipped\tconflict\torphan\tmatched\tdiffer\tmissing\t")
	line := func(name string, c *Counts) {
		fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t\n", name, c.Source, c.Inserted, c.Updated, c.Unchanged, c.Skipped, c.Conflict, c.Orphan, c.Matched, c.Differ, c.Missing)
	}
	for _, group := range []map[string]*Counts{r.Tables, r.Collection} {
		names := make([]string, 0, len(group))
		for n := range group {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			prefix := ""
			if group == nil {
				continue
			}
			if _, isTable := r.Tables[n]; !isTable {
				prefix = "mongo."
			}
			line(prefix+n, group[n])
		}
	}
	if r.Photos != nil {
		line("photos", r.Photos)
	}
	_ = tw.Flush()
	for _, c := range r.Conflicts {
		fmt.Fprintln(w, "NOT MOVED:", c)
	}
	for _, n := range r.Notes {
		fmt.Fprintln(w, "note:", n)
	}
}
