// Package main implements the quikticket single binary.
//
// Subcommands:
//
//	serve     run the HTTP API + MCP server (+ optional embedded worker)
//	worker    run only background workers (outbox, SLA timers)
//	mcp       run the MCP server over stdio for desktop AI clients
//	migrate   run database migrations (up|down|status|version)
//	seed      create a demo tenant with users and sample data
//	token     mint or revoke an API token
//	version   print build information
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/shaneburrell/quikticket/internal/cli"
	"github.com/shaneburrell/quikticket/internal/version"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := cli.Run(ctx, os.Args[1:]); err != nil {
		if !errors.Is(err, context.Canceled) {
			fmt.Fprintf(os.Stderr, "quikticket: %v\n", err)
		}
		os.Exit(1)
	}
	_ = version.Version
}
