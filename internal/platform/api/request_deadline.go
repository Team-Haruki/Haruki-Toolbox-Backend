package api

import (
	"context"
	"time"

	"github.com/gofiber/fiber/v3"
)

const (
	// DefaultRequestTimeout is how long a request may use its context. The
	// server's own timeouts cover reading the request and writing the answer, not
	// the handler, and nothing cancels a handler whose client has gone away.
	DefaultRequestTimeout = 30 * time.Second

	// AdminRequestTimeout is for the administrator API: log exports, statistics
	// and searches over long periods.
	AdminRequestTimeout = time.Minute

	// AdminBulkTimeout is for administrator actions that work through many users,
	// bindings, grants or orders. Ending one early leaves a part undone.
	AdminBulkTimeout = 10 * time.Minute

	// StoreCheckTimeout and IdentityCheckTimeout bound the checks before a handler
	// runs: the first those that only read the user store, the second those that
	// also ask Kratos or Hydra. Out of time, a check answers 503.
	StoreCheckTimeout    = 3 * time.Second
	IdentityCheckTimeout = 5 * time.Second

	cleanupTimeout = 5 * time.Second
)

// RequestDeadline gives the request context a deadline of limit from now, in
// place of the one it has. Registered for all requests it sets the default;
// on a route or group it is the exception for that route. The context ends with
// the request, so work that goes on after the answer needs one of its own.
func RequestDeadline(limit time.Duration) fiber.Handler {
	return func(c fiber.Ctx) error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Context()), limit)
		defer cancel()
		c.SetContext(ctx)
		return c.Next()
	}
}

// NoRequestDeadline is for routes whose handler limits its work itself.
func NoRequestDeadline(c fiber.Ctx) error {
	c.SetContext(context.WithoutCancel(c.Context()))
	return c.Next()
}

// CleanupContext is for what has to be done even when the deadline of the request
// has passed: audit entries, dropping caches of what it has changed, and giving
// back what it had reserved.
func CleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
}
