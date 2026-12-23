package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/stescobedo92/json_commit/internal/cli"
)

func main() {
	// The first interrupt asks the running command to stop in an orderly
	// way. A second one ends the process at once.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	go func() {
		<-ctx.Done()
		stop()
	}()

	app := &cli.App{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr, Getenv: os.Getenv}
	os.Exit(app.Run(ctx, os.Args[1:]))
}
