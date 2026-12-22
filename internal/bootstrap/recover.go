package bootstrap

import (
	"fmt"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"

	"github.com/gofiber/fiber/v3"
)

// recoverPanics answers 500 when a handler panics; fasthttp would let the
// panic end the process. It is registered twice: before everything else, for a
// panic in a middleware, and after the access log, so that a panicking request
// is logged and answered like any other. It covers the handler's goroutine
// only (see background.Guard for the others).
func recoverPanics(c fiber.Ctx) (err error) {
	defer func() {
		recovered := recover()
		if recovered == nil {
			return
		}
		// The route pattern, not the path: a path can carry a credential.
		requestID := harukiAPIHelper.RequestID(c)
		harukiBackground.LogPanic("request handler "+c.Method()+" "+c.Route().Path+" request_id="+requestID, recovered)

		// Whatever the handler had set (a public cache policy, a cookie, half a
		// body) does not belong to the error answer.
		csp := string(c.Response().Header.Peek(fiber.HeaderContentSecurityPolicy))
		c.Response().Reset()
		if csp != "" {
			c.Set(fiber.HeaderContentSecurityPolicy, csp)
		}
		c.Set(fiber.HeaderXRequestID, requestID)
		c.Set(fiber.HeaderCacheControl, "private, no-store")
		err = harukiAPIHelper.ErrorInternal(c, fmt.Errorf("panic: %v", recovered), "internal server error")
	}()
	return c.Next()
}
