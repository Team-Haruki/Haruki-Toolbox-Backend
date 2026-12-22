package oauth2

import (
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/fairslots"

	"github.com/gofiber/fiber/v3"
)

// Requests to the token and device authorization endpoints hold a database
// connection for the client's grants, and Hydra hashes a client secret for each
// of them, so only so many run at a time. They are shared by client address. The
// client ID never decides alone: it is public, and anybody could use up the
// share of the client they name. Confidential device clients have places of
// their own, because the polls of public ones need no secret.
var (
	tokenGrantAdmission              = fairslots.New(16, 64)
	confidentialDeviceAdmission      = fairslots.New(8, 32)
	confidentialDeviceIssueAdmission = fairslots.New(8, 32)
)

const (
	// Half of the places, so that a second address always finds some.
	tokenRequestsPerAddress        = 8
	confidentialRequestsPerAddress = 4
)

// Requests over a share wait this long for their turn before the 503.
var admissionPatience = 2 * time.Second

func admitTokenRequest(c fiber.Ctx, gate *fairslots.Gate) (release func(), ok bool) {
	running := tokenRequestsPerAddress
	if gate != tokenGrantAdmission {
		running = confidentialRequestsPerAddress
	}
	release, _, ok = gate.Acquire(c.Context(), admissionPatience, fairslots.Share{Name: c.IP(), Running: running, Waiting: 2 * running})
	return release, ok
}

// admitConfidentialDeviceIssue also keeps one client of an address, such as a
// server that hosts several, from using up what the others need.
func admitConfidentialDeviceIssue(c fiber.Ctx, clientID string) (release func(), ok bool) {
	address := c.IP()
	release, _, ok = confidentialDeviceIssueAdmission.Acquire(c.Context(), admissionPatience,
		fairslots.Share{Name: address, Running: confidentialRequestsPerAddress, Waiting: 2 * confidentialRequestsPerAddress},
		fairslots.Share{Name: address + "|" + clientID, Running: 2, Waiting: confidentialRequestsPerAddress})
	return release, ok
}
