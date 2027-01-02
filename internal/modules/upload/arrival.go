package upload

import (
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/uploadtrace"

	"github.com/gofiber/fiber/v3"
)

// noteArrival notes that a request of the user came in. It goes right behind the
// check of who that is: much of what is refused later leaves no upload log.
func noteArrival(traces *uploadtrace.Recorder, step uploadtrace.Step) fiber.Handler {
	return func(c fiber.Ctx) error {
		userID, _ := c.Locals("userID").(string)
		traces.Reached(userID, step)
		return c.Next()
	}
}
