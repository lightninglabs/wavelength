package build

import (
	"context"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/stateactor/logctx"
)

// ContextWithLogger returns a new context with the given logger attached. This
// allows loggers to be propagated through the call stack via context, reducing
// the need to pass loggers as explicit function parameters.
//
// The logger is stored under the stateactor logctx key, which the actor
// runtime also uses. Keeping a single key means a logger attached by the actor
// runtime is visible here, and the reverse.
func ContextWithLogger(ctx context.Context, log btclog.Logger) context.Context {
	return logctx.ContextWithLogger(ctx, log)
}

// LoggerFromContext extracts a logger from the context. If no logger is
// present in the context, it returns btclog.Disabled which safely no-ops all
// log calls. This makes it safe to use in any context without nil checks.
func LoggerFromContext(ctx context.Context) btclog.Logger {
	return logctx.LoggerFromContext(ctx)
}

// MustLoggerFromContext extracts a logger from the context. If no logger is
// present, it panics. Use this only in code paths where you're certain a logger
// should have been added to the context earlier in the call chain.
func MustLoggerFromContext(ctx context.Context) btclog.Logger {
	return logctx.MustLoggerFromContext(ctx)
}
