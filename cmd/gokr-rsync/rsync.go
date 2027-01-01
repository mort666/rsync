// Tool gokr-rsync is an rsync Go implementation.
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/gokrazy/rsync/rsynccmd"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	cmd := rsynccmd.Command(os.Args[0], os.Args[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	res, err := cmd.Run(ctx)
	if err != nil {
		log.Fatal(err)
	}
	if code := res.ExitCode(); code != 0 {
		log.Printf("rsync error: some files could not be transferred or deleted (see previous errors) (code %d)", code)
		os.Exit(code)
	}
}
