package bootstrap

import (
	"errors"
	"net"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/valyala/fasthttp"
)

// fasthttp refuses a request above its body limit as soon as it knows the size
// and closes the connection. The kernel then resets it, because the rest of the
// body arrives unread, and a proxy that is still sending reports a 502 or a
// broken connection instead of the 413. So what is left of the body is read and
// thrown away before the answer, within these limits; beyond them the request
// is refused at once, as fasthttp does.
const (
	maxDiscardedBody     = 128 << 20 // twice the default upload limit
	maxDiscardTime       = 10 * time.Second
	maxDiscardStall      = 2 * time.Second
	discardTailWait      = 250 * time.Millisecond
	concurrentDiscards   = 16
	discardBufferSize    = 64 << 10
	refusalWriteTime     = 10 * time.Second
	refusedStatusUserKey = "haruki.refusedStatus"
)

// answerRefusedRequests wraps the handler for requests that end before routing
// (too large, not received in time, or not a request that can be read).
//
// The answer says its status and nothing else. Fiber would write the text of the
// error into it, and for a request that cannot be read fasthttp quotes the bytes
// that it has received there: the headers that the proxy in front has added are
// among them, and they are not for whoever sent the request.
func answerRefusedRequests(next func(*fasthttp.RequestCtx, error)) func(*fasthttp.RequestCtx, error) {
	slots := make(chan struct{}, concurrentDiscards)
	return func(ctx *fasthttp.RequestCtx, err error) {
		var netErr net.Error
		switch {
		case errors.Is(err, fasthttp.ErrBodyTooLarge):
			select {
			case slots <- struct{}{}:
				discardBody(ctx.Conn(), ctx.Request.Header.ContentLength())
				<-slots
			default:
			}
			ctx.SetUserValue(refusedStatusUserKey, fiber.StatusRequestEntityTooLarge)
		case errors.As(err, &netErr) && netErr.Timeout():
			ctx.SetUserValue(refusedStatusUserKey, fiber.StatusRequestTimeout)
		}
		// fasthttp leaves the write deadline of the previous answer on a reused
		// connection. It may be over, and the refusal would never be sent.
		_ = ctx.Conn().SetWriteDeadline(time.Now().Add(refusalWriteTime))
		next(ctx, err)
		ctx.Response.SetBodyString(fasthttp.StatusMessage(ctx.Response.StatusCode()))
	}
}

// discardBody reads the body that follows on conn. Up to requestHeaderBufferSize
// bytes of it are already in the server's read buffer and cannot be counted, so
// the last part is over when nothing arrives for a moment. So is a chunked body:
// its length is unknown, and a longer wait would delay every such refusal.
func discardBody(conn net.Conn, contentLength int) {
	if contentLength > maxDiscardedBody {
		return
	}
	expected := contentLength - requestHeaderBufferSize
	deadline := time.Now().Add(maxDiscardTime)
	buf := make([]byte, discardBufferSize)
	for total := 0; total < maxDiscardedBody; {
		wait := discardTailWait
		if total < expected {
			wait = maxDiscardStall
		}
		readBy := time.Now().Add(wait)
		if readBy.After(deadline) {
			readBy = deadline
		}
		if conn.SetReadDeadline(readBy) != nil {
			return
		}
		n, err := conn.Read(buf)
		total += n
		if err != nil {
			return
		}
	}
}

// logRefusedStatus gives the access log the status of a refused request. Fiber
// runs the middleware for it but sets the status only afterwards, so the log
// would show 200.
func logRefusedStatus(c fiber.Ctx) error {
	if status, ok := c.RequestCtx().UserValue(refusedStatusUserKey).(int); ok {
		return fiber.NewError(status)
	}
	return c.Next()
}
