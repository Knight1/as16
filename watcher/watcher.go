// Package watcher tracks free, reassigned and transferred 16-bit AS numbers
// in the RIPE NCC region.
package watcher

import (
	"context"
	"errors"
	"flag"
	"io"
	"log"
	"time"
)

// Run parses the command line, runs the watcher and returns the exit code.
func Run(ctx context.Context, args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("as16", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data", "data", "directory for state and output files")
	interval := fs.Duration("interval", time.Hour, "time between checks")
	once := fs.Bool("once", false, "check once and exit")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		log.Printf("unexpected argument %q", fs.Arg(0))
		return 2
	}
	if *interval < time.Minute {
		log.Print("interval must be at least 1m")
		return 2
	}
	if *once {
		if err := check(ctx, *dataDir); err != nil {
			log.Printf("check failed: %v", err)
			return 1
		}
		return 0
	}
	watch(ctx, *dataDir, *interval)
	return 0
}

// watch checks repeatedly until ctx is done.
func watch(ctx context.Context, dataDir string, interval time.Duration) {
	for {
		if err := check(ctx, dataDir); err != nil && ctx.Err() == nil {
			log.Printf("check failed, will retry in %s: %v", interval, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// check downloads whatever changed and updates the data directory.
func check(ctx context.Context, dataDir string) error {
	files, err := fetchAll(ctx, dataDir)
	if err != nil {
		return err
	}
	snap, err := loadSnapshot(files)
	if err != nil {
		return err
	}
	transfers, err := loadFile(files.transfers, false, parseTransfers)
	if err != nil {
		return err
	}
	return update(dataDir, snap, transfers)
}
