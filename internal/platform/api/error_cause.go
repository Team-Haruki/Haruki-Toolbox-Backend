package api

import (
	"errors"
	"fmt"

	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/redact"

	"github.com/gofiber/fiber/v3"
)

type errorCauseKey struct{}

// errNoCause in the log means that a caller was missed.
var errNoCause = errors.New("no cause was given")

// maxLoggedCauseBytes bounds a cause in the log: an error can quote the whole
// answer of another server.
const maxLoggedCauseBytes = 2048

// LogInternalErrors is the middleware that logs why a request was answered with
// 500: one line for each such answer, whichever handler or helper decided on it.
// Whoever turns an error into the answer passes it to ErrorInternal,
// InternalError or SetErrorCause and does not log it. An error that a handler
// returns to Fiber needs none of them.
func LogInternalErrors(c fiber.Ctx) error {
	err := c.Next()
	status := c.Response().StatusCode()
	if err != nil {
		// Fiber's error handler writes this answer later.
		status = fiber.StatusInternalServerError
		if answer, ok := errors.AsType[*fiber.Error](err); ok {
			status = answer.Code
		}
		SetErrorCause(c, err)
	}
	if status == fiber.StatusInternalServerError {
		cause, _ := c.Locals(errorCauseKey{}).(error)
		if cause == nil {
			cause = errNoCause
		}
		// The route pattern, not the path: a path can carry a credential.
		harukiLogger.Errorf("500 %s %s request_id=%s: %s", c.Method(), c.Route().Path, RequestID(c), trimAndLimit(redact.Cause(cause), maxLoggedCauseBytes))
	}
	return err
}

// SetErrorCause keeps cause for the log in case the request is answered with
// 500. It is for an answer that does not go through ErrorInternal: one with a
// body of its own, or with the status another server sent.
func SetErrorCause(c fiber.Ctx, cause error) {
	setErrorCause(c, cause, "")
}

// InternalError is ErrorInternal for a function that returns the answer to its
// handler instead of writing it.
func InternalError(c fiber.Ctx, cause error, message string) *fiber.Error {
	setErrorCause(c, cause, message)
	return fiber.NewError(fiber.StatusInternalServerError, message)
}

func setErrorCause(c fiber.Ctx, cause error, message string) {
	// A bare *fiber.Error says what the client is told. Whoever made it for a
	// 500 has already said more.
	if _, bare := cause.(*fiber.Error); bare && c.Locals(errorCauseKey{}) != nil {
		return
	}
	if cause == nil {
		if message == "" {
			return
		}
		cause = errNoCause
	}
	if message != "" {
		cause = fmt.Errorf("%s: %w", message, cause)
	}
	c.Locals(errorCauseKey{}, cause)
}
