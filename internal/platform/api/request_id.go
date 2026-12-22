package api

import (
	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
)

const maxClientRequestIDBytes = 64

type requestIDKey struct{}

// RequestID returns the ID the backend gave the request. It is in the
// X-Request-ID header of the answer, the access log, the system log and the
// upload log, so that a report about one answer leads to what was logged about
// it. The first call creates it, usually AssignRequestID.
//
// An ID the client sends is never used for this: it can repeat, and anybody can
// send the one of somebody else. ClientRequestID returns it for logging.
func RequestID(c fiber.Ctx) string {
	if id, ok := c.Locals(requestIDKey{}).(string); ok {
		return id
	}
	id := uuid.NewString()
	c.Locals(requestIDKey{}, id)
	c.Set(fiber.HeaderXRequestID, id)
	return id
}

// AssignRequestID is the middleware that gives every request its ID.
func AssignRequestID(c fiber.Ctx) error {
	RequestID(c)
	return c.Next()
}

// ClientRequestID returns the X-Request-ID the client sent, for a log field of
// its own: only letters, digits, '-', '_' and '.', cut to 64 of them, and empty
// without any.
func ClientRequestID(c fiber.Ctx) string {
	id := make([]byte, 0, maxClientRequestIDBytes)
	for _, b := range []byte(c.Get(fiber.HeaderXRequestID)) {
		if len(id) == maxClientRequestIDBytes {
			break
		}
		if b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '-' || b == '_' || b == '.' {
			id = append(id, b)
		}
	}
	return string(id)
}
