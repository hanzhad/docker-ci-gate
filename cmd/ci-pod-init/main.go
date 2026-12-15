package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/hanzhad/self-hosted-ci-runners/internal/podinit"
)

var version = "v2.0.0-dev"

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-v") {
		fmt.Printf("ci-pod-init %s\n", version)
		return
	}
	cfg := podinit.ConfigFromEnv(os.Getenv)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	if err := podinit.Run(ctx, cfg); err != nil {
		fmt.Fprintf(os.Stderr, "ci-pod-init: %v\n", err)
		os.Exit(1)
	}
}
