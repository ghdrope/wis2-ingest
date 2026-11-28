package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/ghdrope/wis2-ingest/pkg/utils"

	"go.uber.org/zap"
)

func main() {
	os.Exit(run())
}

// run is main without os.Exit, so the deferred calls (signal handler, log
// flush) always run before the process exits.
func run() int {
	// The context is cancelled on SIGINT/SIGTERM, which stops the ingestor.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	logger, err := zap.NewProduction()
	if err != nil {
		panic(err)
	}
	defer func() {
		_ = logger.Sync()
	}()

	zap.ReplaceGlobals(logger)

	if utils.IsDebug() {
		zap.L().Info("🐛 DEBUG MODE ENABLED")
	}

	if err := Execute(ctx); err != nil {
		zap.L().Error("fatal error during execution", zap.Error(err))
		return 1
	}
	return 0
}
