package api

import (
	"strings"

	"github.com/gofiber/fiber/v3"
)

// RequestBodyIsPlain reports whether every Content-Encoding field of the
// request (and every coding listed in one) is absent or identity.
func RequestBodyIsPlain(c fiber.Ctx) bool {
	return identityContentEncoding(c.Request().Header.PeekAll(fiber.HeaderContentEncoding))
}

func identityContentEncoding(fields [][]byte) bool {
	for _, field := range fields {
		for coding := range strings.SplitSeq(string(field), ",") {
			if coding = strings.TrimSpace(coding); coding != "" && !strings.EqualFold(coding, "identity") {
				return false
			}
		}
	}
	return true
}
