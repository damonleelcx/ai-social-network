// Package migrate moves the US copy's accounts into the China copy: Postgres, the MongoDB chat
// store and the photo files. Everything is read from the source and written to the target with
// upserts by primary key or _id, so a run can be repeated; a dry run does all of it inside a
// transaction that is rolled back, so its counts are exact. See docs/play-china-relay.md.
package migrate

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// IDOffset moves the US copy's numeric ids (bigserial keys) clear of China's own. It is fixed,
// so a second run lands on the same rows, and small enough that ids stay exact as JavaScript
// numbers in the app.
const IDOffset int64 = 1_000_000_000_000

// DefaultSkip are tables that hold nothing of a person's: the migration ledger, sign-in
// throttling, and mail already queued in the US (sending it again from China would repeat it).
var DefaultSkip = []string{"public.schema_migrations", "public.auth_failures", "public.outbox"}

// extraRefs are columns that hold a bigserial id without a foreign key.
var extraRefs = map[string]string{"public.episode_summaries.upto_event_id": "public.events"}

type column struct{ name, typ string }

type table struct {
	name      string // schema.table
	ident     string // quoted
	cols      []column
	pk        []string
	serial    string          // the bigserial primary key column, if any
	offset    map[string]bool // columns that carry a bigserial id
	userCols  []string        // columns that point at users.id
	userOwned bool            // reaches users through foreign keys: upserted, not just inserted
	tsCols    []string        // timestamptz columns, for --since
}

type fk struct{ table, col, refTable, refCol string }

type catalog struct {
	tables map[string]*table
	fks    []fk
	serial map[string]string // table -> serial column (from the target)
}

func quote(schemaTable string) string {
	s, t, _ := strings.Cut(schemaTable, ".")
	return pgx.Identifier{s, t}.Sanitize()
}

func qcol(c string) string { return pgx.Identifier{c}.Sanitize() }

// session makes text forms of values identical on both sides.
func session(ctx context.Context, c *pgx.Conn) error {
	_, err := c.Exec(ctx, `SET TIME ZONE 'UTC'; SET DateStyle = 'ISO, MDY'; SET IntervalStyle = 'postgres'; SET extra_float_digits = 3`)
	return err
}

type tableCols struct {
	cols   []column
	defs   map[string]string
	pk     []string
	exists bool
}

func readCatalog(ctx context.Context, c *pgx.Conn) (map[string]*tableCols, []fk, error) {
	out := map[string]*tableCols{}
	rows, err := c.Query(ctx, `SELECT n.nspname||'.'||c.relname, a.attname, format_type(a.atttypid, a.atttypmod), coalesce(pg_get_expr(d.adbin, d.adrelid), '')
		FROM pg_attribute a JOIN pg_class c ON c.oid=a.attrelid JOIN pg_namespace n ON n.oid=c.relnamespace
		LEFT JOIN pg_attrdef d ON d.adrelid=a.attrelid AND d.adnum=a.attnum
		WHERE c.relkind='r' AND n.nspname IN ('public','hidden') AND a.attnum>0 AND NOT a.attisdropped AND a.attgenerated=''
		ORDER BY 1, a.attnum`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var t, col, typ, def string
		if err := rows.Scan(&t, &col, &typ, &def); err != nil {
			rows.Close()
			return nil, nil, err
		}
		tc := out[t]
		if tc == nil {
			tc = &tableCols{defs: map[string]string{}, exists: true}
			out[t] = tc
		}
		tc.cols = append(tc.cols, column{col, typ})
		tc.defs[col] = def
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows, err = c.Query(ctx, `SELECT n.nspname||'.'||c.relname, a.attname
		FROM pg_index i JOIN pg_class c ON c.oid=i.indrelid JOIN pg_namespace n ON n.oid=c.relnamespace
		CROSS JOIN LATERAL unnest(i.indkey::int2[]) WITH ORDINALITY AS k(attnum, ord)
		JOIN pg_attribute a ON a.attrelid=c.oid AND a.attnum=k.attnum
		WHERE i.indisprimary AND n.nspname IN ('public','hidden') ORDER BY 1, k.ord`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var t, col string
		if err := rows.Scan(&t, &col); err != nil {
			rows.Close()
			return nil, nil, err
		}
		if tc := out[t]; tc != nil {
			tc.pk = append(tc.pk, col)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var fks []fk
	rows, err = c.Query(ctx, `SELECT n1.nspname||'.'||c1.relname, a1.attname, n2.nspname||'.'||c2.relname, a2.attname
		FROM pg_constraint con
		JOIN pg_class c1 ON c1.oid=con.conrelid JOIN pg_namespace n1 ON n1.oid=c1.relnamespace
		JOIN pg_class c2 ON c2.oid=con.confrelid JOIN pg_namespace n2 ON n2.oid=c2.relnamespace
		CROSS JOIN LATERAL unnest(con.conkey, con.confkey) AS k(src, dst)
		JOIN pg_attribute a1 ON a1.attrelid=con.conrelid AND a1.attnum=k.src
		JOIN pg_attribute a2 ON a2.attrelid=con.confrelid AND a2.attnum=k.dst
		WHERE con.contype='f' AND n1.nspname IN ('public','hidden') ORDER BY 1, 2`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var f fk
		if err := rows.Scan(&f.table, &f.col, &f.refTable, &f.refCol); err != nil {
			rows.Close()
			return nil, nil, err
		}
		fks = append(fks, f)
	}
	rows.Close()
	return out, fks, rows.Err()
}

func migrations(ctx context.Context, c *pgx.Conn) (map[string]bool, error) {
	rows, err := c.Query(ctx, `SELECT name FROM schema_migrations`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out[n] = true
	}
	return out, rows.Err()
}

// buildCatalog describes every table both sides have, in an order where a row's parents come
// first. The target's schema decides types, keys and foreign keys.
func buildCatalog(ctx context.Context, src, dst *pgx.Conn, skip []string) (*catalog, []string, error) {
	sm, err := migrations(ctx, src)
	if err != nil {
		return nil, nil, fmt.Errorf("source migrations: %w", err)
	}
	dm, err := migrations(ctx, dst)
	if err != nil {
		return nil, nil, fmt.Errorf("target migrations: %w", err)
	}
	var missing []string
	for m := range sm {
		if !dm[m] {
			missing = append(missing, m)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, nil, fmt.Errorf("the target lacks migrations the source has (deploy the China copy first): %s", strings.Join(missing, ", "))
	}
	scols, _, err := readCatalog(ctx, src)
	if err != nil {
		return nil, nil, err
	}
	dcols, fks, err := readCatalog(ctx, dst)
	if err != nil {
		return nil, nil, err
	}
	skipped := map[string]bool{}
	for _, s := range skip {
		if !strings.Contains(s, ".") {
			s = "public." + s
		}
		skipped[s] = true
	}
	var notes []string
	cat := &catalog{tables: map[string]*table{}, fks: fks, serial: map[string]string{}}
	for name, d := range dcols {
		if len(d.pk) == 1 && d.cols != nil && strings.HasPrefix(d.defs[d.pk[0]], "nextval(") {
			for _, c := range d.cols {
				if c.name == d.pk[0] && (c.typ == "bigint" || c.typ == "integer") {
					cat.serial[name] = c.name
				}
			}
		}
	}
	for name, d := range dcols {
		s := scols[name]
		if skipped[name] {
			continue
		}
		if s == nil {
			notes = append(notes, fmt.Sprintf("%s: only in the target, left alone", name))
			continue
		}
		if len(d.pk) == 0 {
			return nil, nil, fmt.Errorf("%s has no primary key, so it can't be upserted; skip it with --skip-tables", name)
		}
		have := map[string]bool{}
		for _, c := range s.cols {
			have[c.name] = true
		}
		t := &table{name: name, ident: quote(name), pk: d.pk, offset: map[string]bool{}}
		for _, c := range d.cols {
			if have[c.name] {
				t.cols = append(t.cols, c)
				if c.typ == "timestamp with time zone" {
					t.tsCols = append(t.tsCols, c.name)
				}
			}
		}
		for _, c := range s.cols {
			found := false
			for _, tc := range t.cols {
				found = found || tc.name == c.name
			}
			if !found {
				notes = append(notes, fmt.Sprintf("%s.%s: only in the source, not copied", name, c.name))
			}
		}
		if col, ok := cat.serial[name]; ok {
			t.serial, t.offset[col] = col, true
		}
		if name == "public.users" {
			t.userCols = []string{"id"} // an account that isn't moving isn't copied either
		}
		cat.tables[name] = t
	}
	for name := range scols {
		if dcols[name] == nil && !skipped[name] {
			return nil, nil, fmt.Errorf("%s is in the source but not the target", name)
		}
	}
	for _, f := range fks {
		t := cat.tables[f.table]
		if t == nil {
			continue
		}
		if col, ok := cat.serial[f.refTable]; ok && col == f.refCol {
			t.offset[f.col] = true
		}
		if f.refTable == "public.users" && f.refCol == "id" {
			t.userCols = append(t.userCols, f.col)
		}
		if skipped[f.refTable] && f.refTable != f.table {
			return nil, nil, fmt.Errorf("%s.%s points at %s, which is skipped", f.table, f.col, f.refTable)
		}
	}
	for ref, refTable := range extraRefs {
		tname := ref[:strings.LastIndex(ref, ".")]
		if t := cat.tables[tname]; t != nil {
			if _, ok := cat.serial[refTable]; ok {
				t.offset[ref[len(tname)+1:]] = true
			}
		}
	}
	// Moved accounts are written down as the global edition (internal/edition): on the China copy an
	// unset edition would mean the China one. The source needs the column to say so.
	if u := cat.tables["public.users"]; u != nil {
		has := false
		for _, c := range u.cols {
			has = has || c.name == "edition"
		}
		if !has {
			return nil, nil, errors.New("users.edition is missing on one side: deploy this version (migration 0027) to both copies first")
		}
	}
	// A table belongs to people if it reaches users through foreign keys.
	owned := map[string]bool{"public.users": true}
	for changed := true; changed; {
		changed = false
		for _, f := range fks {
			if owned[f.refTable] && !owned[f.table] {
				owned[f.table], changed = true, true
			}
		}
	}
	for name, t := range cat.tables {
		t.userOwned = owned[name]
	}
	sort.Strings(notes)
	return cat, notes, nil
}

// order puts parents before children. A cycle between tables is an error; a table pointing at
// itself is handled by retrying the rows whose parent wasn't there yet.
func (c *catalog) order() ([]*table, error) {
	deps := map[string]map[string]bool{}
	for name := range c.tables {
		deps[name] = map[string]bool{}
	}
	for _, f := range c.fks {
		if c.tables[f.table] != nil && c.tables[f.refTable] != nil && f.table != f.refTable {
			deps[f.table][f.refTable] = true
		}
	}
	var out []*table
	done := map[string]bool{}
	for len(done) < len(c.tables) {
		var ready []string
		for name, d := range deps {
			if done[name] {
				continue
			}
			ok := true
			for p := range d {
				ok = ok && done[p]
			}
			if ok {
				ready = append(ready, name)
			}
		}
		if len(ready) == 0 {
			return nil, errors.New("foreign keys form a cycle between tables")
		}
		sort.Strings(ready)
		for _, n := range ready {
			done[n] = true
			out = append(out, c.tables[n])
		}
	}
	return out, nil
}

type row []*string

func (t *table) key(r row) string {
	var b strings.Builder
	for _, p := range t.pk {
		for i, c := range t.cols {
			if c.name == p {
				if r[i] != nil {
					b.WriteString(*r[i])
				}
				b.WriteByte(0)
			}
		}
	}
	return b.String()
}

// readRows reads a table as text, so every type round-trips exactly. With since set, only rows
// with a timestamp at or after it (a table without timestamps is read whole).
func readRows(ctx context.Context, c *pgx.Conn, t *table, since time.Time) ([]row, error) {
	sel := make([]string, len(t.cols))
	for i, col := range t.cols {
		sel[i] = qcol(col.name) + "::text"
	}
	q := "SELECT " + strings.Join(sel, ", ") + " FROM " + t.ident
	var args []any
	if !since.IsZero() && len(t.tsCols) > 0 {
		var or []string
		for _, ts := range t.tsCols {
			or = append(or, qcol(ts)+" >= $1")
		}
		q += " WHERE " + strings.Join(or, " OR ")
		args = append(args, since)
	}
	order := make([]string, len(t.pk))
	for i, p := range t.pk {
		order[i] = qcol(p)
	}
	q += " ORDER BY " + strings.Join(order, ", ")
	rows, err := c.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", t.name, err)
	}
	defer rows.Close()
	var out []row
	for rows.Next() {
		r := make(row, len(t.cols))
		dest := make([]any, len(t.cols))
		for i := range r {
			dest[i] = &r[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// transform moves bigserial ids by IDOffset, and drops rows of accounts that aren't moving.
// It reports whether the row is kept.
func (t *table) transform(r row, skipUsers map[string]bool) (bool, error) {
	for i, c := range t.cols {
		if r[i] == nil {
			continue
		}
		if t.offset[c.name] {
			n, err := strconv.ParseInt(*r[i], 10, 64)
			if err != nil {
				return false, fmt.Errorf("%s.%s: %q isn't a number", t.name, c.name, *r[i])
			}
			s := strconv.FormatInt(n+IDOffset, 10)
			r[i] = &s
		}
	}
	if t.name == "public.users" {
		for i, c := range t.cols {
			if c.name == "edition" && r[i] == nil {
				g := "global"
				r[i] = &g
			}
		}
	}
	for _, uc := range t.userCols {
		for i, c := range t.cols {
			if c.name == uc && r[i] != nil && skipUsers[*r[i]] {
				return false, nil
			}
		}
	}
	return true, nil
}

func (t *table) upsertSQL() string {
	cols := make([]string, len(t.cols))
	vals := make([]string, len(t.cols))
	isPK := map[string]bool{}
	for _, p := range t.pk {
		isPK[p] = true
	}
	var set, differ []string
	for i, c := range t.cols {
		cols[i] = qcol(c.name)
		vals[i] = fmt.Sprintf("$%d::%s", i+1, c.typ)
		if !isPK[c.name] {
			set = append(set, qcol(c.name)+" = EXCLUDED."+qcol(c.name))
			differ = append(differ, "t."+qcol(c.name)+"::text IS DISTINCT FROM EXCLUDED."+qcol(c.name)+"::text")
		}
	}
	pk := make([]string, len(t.pk))
	for i, p := range t.pk {
		pk[i] = qcol(p)
	}
	q := "INSERT INTO " + t.ident + " AS t (" + strings.Join(cols, ", ") + ") VALUES (" + strings.Join(vals, ", ") + ")"
	switch {
	case !t.userOwned:
		// Shared tables (caches, the ban list): what China already has stays.
		q += " ON CONFLICT DO NOTHING"
	case len(set) == 0:
		q += " ON CONFLICT (" + strings.Join(pk, ", ") + ") DO NOTHING"
	default:
		q += " ON CONFLICT (" + strings.Join(pk, ", ") + ") DO UPDATE SET " + strings.Join(set, ", ") + " WHERE " + strings.Join(differ, " OR ")
	}
	return q + " RETURNING (xmax = 0)"
}

type outcome int

const (
	inserted outcome = iota
	updated
	unchanged
	conflict // another unique key (an address, a code) is taken in China
	orphan   // its parent row isn't in China (yet)
)

// put writes one row under a savepoint, so a refused row doesn't end the transaction.
func put(ctx context.Context, tx pgx.Tx, q string, r row) (outcome, string, error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return 0, "", err
	}
	args := make([]any, len(r))
	for i, v := range r {
		if v == nil {
			args[i] = nil
		} else {
			args[i] = *v
		}
	}
	var fresh bool
	err = sp.QueryRow(ctx, q, args...).Scan(&fresh)
	if err == nil || errors.Is(err, pgx.ErrNoRows) {
		if cerr := sp.Commit(ctx); cerr != nil {
			return 0, "", cerr
		}
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return unchanged, "", nil
		case fresh:
			return inserted, "", nil
		default:
			return updated, "", nil
		}
	}
	_ = sp.Rollback(ctx)
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "23505":
			return conflict, pe.ConstraintName, nil
		case "23503":
			return orphan, pe.ConstraintName, nil
		}
	}
	return 0, "", err
}
