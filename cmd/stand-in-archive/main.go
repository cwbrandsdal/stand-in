// Command stand-in-archive administers the local conversation archive.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/archive"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := archive.Command(ctx, os.Args[1:], os.Stdin, os.Stdout)
	cancel()
	if err == nil {
		return
	}
	if errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "archive operation interrupted")
		os.Exit(1)
	}
	// Driver and filesystem errors can contain connection details and data.
	// Never include the original error text in service logs.
	fmt.Fprintln(os.Stderr, "archive operation failed, check configuration, access, queue state and integrity")
	os.Exit(1)
}
