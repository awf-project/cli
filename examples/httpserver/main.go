// Command httpserver runs a minimal standalone HTTP server with graceful shutdown.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	os.Exit(runExitCode())
}

func runExitCode() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	if err := run(ctx, os.Args[1:], logger); err != nil {
		logger.Error("http server failed", "error", err)
		return 1
	}
	return 0
}

func run(ctx context.Context, args []string, logger *slog.Logger) error {
	fs := flag.NewFlagSet("httpserver", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	addr := fs.String("addr", ":8080", "TCP address to listen on (for example :8080 or 127.0.0.1:9000)")
	shutdownTimeout := fs.Duration("shutdown-timeout", defaultShutdownTimeout, "maximum time to drain in-flight requests")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parse flags: %w", err)
	}
	if *shutdownTimeout <= 0 {
		return fmt.Errorf("shutdown-timeout must be positive, got %s", *shutdownTimeout)
	}

	srv := NewServer(*addr, logger)
	srv.shutdownTimeout = *shutdownTimeout

	return srv.Run(ctx)
}
