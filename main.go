// Command as16 watches the RIPE NCC region for free 16-bit AS numbers.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	dataDir := flag.String("data", "data", "directory for state and output files")
	interval := flag.Duration("interval", time.Hour, "time between checks")
	once := flag.Bool("once", false, "check once and exit")
	flag.Parse()
	if *interval < time.Minute {
		log.Fatal("interval must be at least 1m")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	for {
		err := check(ctx, *dataDir)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if *once {
				log.Fatalf("check failed: %v", err)
			}
			log.Printf("check failed, will retry in %s: %v", *interval, err)
		}
		if *once {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(*interval):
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
