// migrate-us-to-cn moves the US copy's accounts into the China copy: Postgres, the MongoDB chat
// store and the photo files. It only ever reads the source. Run it from a machine that reaches
// both sides (port-forwards or SSH tunnels); see docs/play-china-relay.md for the cutover.
//
//	migrate-us-to-cn copy   [--dry-run] [--since 2026-12-20T00:00:00Z] [flags]
//	migrate-us-to-cn verify [flags]
//
// Connection strings may come from the environment instead of flags, so passwords stay out of
// shell history: MIGRATE_SOURCE_PG, MIGRATE_TARGET_PG, MIGRATE_SOURCE_MONGO, MIGRATE_TARGET_MONGO.
// S3 credentials come from the usual AWS environment or profile.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/damonleelcx/ai-social-network/internal/migrate"
	"github.com/damonleelcx/ai-social-network/internal/photostore"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "migrate-us-to-cn:", err)
		os.Exit(1)
	}
}

func usage() error {
	return errors.New("usage: migrate-us-to-cn copy|verify [flags]  (migrate-us-to-cn copy -h lists them)")
}

func run(args []string) error {
	if len(args) == 0 {
		return usage()
	}
	cmd := args[0]
	if cmd != "copy" && cmd != "verify" {
		return usage()
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	srcPG := fs.String("source-pg", os.Getenv("MIGRATE_SOURCE_PG"), "US Postgres URL (or MIGRATE_SOURCE_PG)")
	dstPG := fs.String("target-pg", os.Getenv("MIGRATE_TARGET_PG"), "China Postgres URL (or MIGRATE_TARGET_PG)")
	srcMongo := fs.String("source-mongo", os.Getenv("MIGRATE_SOURCE_MONGO"), "US MongoDB URL (or MIGRATE_SOURCE_MONGO)")
	dstMongo := fs.String("target-mongo", os.Getenv("MIGRATE_TARGET_MONGO"), "China MongoDB URL (or MIGRATE_TARGET_MONGO)")
	srcMongoDB := fs.String("source-mongo-db", "synagent", "US MongoDB database")
	dstMongoDB := fs.String("target-mongo-db", "synagent", "China MongoDB database")
	photosFrom := fs.String("photos-from", "", "US photos: s3://bucket, or a directory")
	photosTo := fs.String("photos-to", "", "China photos: a directory (the node's /photos volume, or a local copy to rsync up)")
	s3Region := fs.String("s3-region", "us-east-1", "region of the photos bucket")
	dry := fs.Bool("dry-run", false, "copy: write nothing, report what would change")
	sinceRaw := fs.String("since", "", "copy: only what changed at or after this RFC 3339 time (the final delta)")
	skip := fs.String("skip-tables", "", "comma-separated schema.table names to leave out, beyond the defaults")
	parts := fs.String("only", "", "comma-separated parts to run: pg, mongo, photos (default all)")
	reportPath := fs.String("report", "", "also write the report as JSON here")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	o := migrate.Options{SourcePG: *srcPG, TargetPG: *dstPG, SourceMongo: *srcMongo, TargetMongo: *dstMongo,
		SourceMongoDB: *srcMongoDB, TargetMongoDB: *dstMongoDB, DryRun: *dry, Log: os.Stderr}
	for _, s := range strings.Split(*skip, ",") {
		if s = strings.TrimSpace(s); s != "" {
			o.Skip = append(o.Skip, s)
		}
	}
	for _, p := range strings.Split(*parts, ",") {
		if p = strings.TrimSpace(p); p != "" {
			if p != "pg" && p != "mongo" && p != "photos" {
				return fmt.Errorf("--only: unknown part %q", p)
			}
			o.Parts = append(o.Parts, p)
		}
	}
	if *sinceRaw != "" {
		t, err := time.Parse(time.RFC3339, *sinceRaw)
		if err != nil {
			return fmt.Errorf("--since: %w", err)
		}
		o.Since = t
	}
	if o.SourcePG == "" || o.TargetPG == "" {
		return errors.New("both Postgres URLs are required (the Mongo and photo steps follow the rows that move)")
	}
	needs := func(p string) bool {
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
	if needs("mongo") && (o.SourceMongo == "" || o.TargetMongo == "") {
		return errors.New("both MongoDB URLs are required (or leave mongo out with --only)")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if needs("photos") {
		if *photosFrom == "" || *photosTo == "" {
			return errors.New("--photos-from and --photos-to are required (or leave photos out with --only)")
		}
		if bucket, ok := strings.CutPrefix(*photosFrom, "s3://"); ok {
			s3, err := photostore.NewS3(ctx, strings.TrimRight(bucket, "/"), *s3Region, "")
			if err != nil {
				return err
			}
			o.PhotosFrom = s3
		} else {
			o.PhotosFrom = &photostore.Disk{Dir: *photosFrom}
		}
		if strings.HasPrefix(*photosTo, "s3://") {
			return errors.New("--photos-to is a directory: the China copy keeps photos on disk")
		}
		o.PhotosTo = &photostore.Disk{Dir: *photosTo}
	}
	var rep *migrate.Report
	var err error
	if cmd == "copy" {
		rep, err = migrate.Run(ctx, o)
	} else {
		rep, err = migrate.Verify(ctx, o)
	}
	if err != nil {
		return err
	}
	rep.Print(os.Stdout)
	if *reportPath != "" {
		b, _ := json.MarshalIndent(rep, "", "  ")
		if err := os.WriteFile(*reportPath, b, 0o600); err != nil {
			return err
		}
	}
	if cmd == "verify" && !rep.Clean() {
		return errors.New("verify: some rows, documents or files are missing or differ (see the table)")
	}
	return nil
}
