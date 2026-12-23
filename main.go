// Command as16 watches the RIPE NCC region for free 16-bit AS numbers.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"as16/watcher"
)

var exit = os.Exit // replaced in tests

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := watcher.Run(ctx, os.Args[1:], os.Stderr)
	stop()
	exit(code)
}
