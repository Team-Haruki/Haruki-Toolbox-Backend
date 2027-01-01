package api

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	platformIdentity "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/identity"

	json "encoding/json/v2"
)

const (
	// KratosSettleTime is how long a change of an identity has to last before it
	// counts. A request in the settings of Kratos ends by writing everything that
	// the identity had when the request began, so one that was running undoes the
	// change. It takes as long as a password hash and a look into the breach
	// service, with one failed try.
	KratosSettleTime = 3 * time.Second
	kratosSettlePoll = 200 * time.Millisecond
)

// kratosKeepLimit is how long Keep goes on, a variable for the tests. An
// administrator waits for the answer, and the user is reserved meanwhile.
var kratosKeepLimit = 10 * time.Second

// AwaitKratosQuiet calls look again and again until it has found nothing to do
// for the time settle. It ends with the first error.
func AwaitKratosQuiet(ctx context.Context, settle time.Duration, look func(context.Context) (acted bool, err error)) error {
	var quietSince time.Time
	for {
		acted, err := look(ctx)
		if err != nil {
			return err
		}
		if acted || quietSince.IsZero() {
			quietSince = time.Now()
		}
		if time.Since(quietSince) >= settle {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(kratosSettlePoll, settle)):
		}
	}
}

const (
	kratosCollisionTries = 5
	kratosCollisionPause = 100 * time.Millisecond
)

// retryKratosCollision tries a change of an identity again after a conflict.
// Kratos writes the names that an identity signs in with anew in every change,
// so of two changes at the same time one gets 409 and stores nothing. An address
// that another identity has is answered in the same way, and still is after the
// last try.
func retryKratosCollision(ctx context.Context, change func() error) error {
	for try := 1; ; try++ {
		err := change()
		if try == kratosCollisionTries || !errors.Is(err, errKratosIdentityConflict) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(kratosCollisionPause):
		}
	}
}

// patchKratosIdentity sends the operations of a JSON patch. Kratos stores all of
// them or none.
func (s *SessionHandler) patchKratosIdentity(ctx context.Context, identityID string, operations any) error {
	return retryKratosCollision(ctx, func() error {
		_, err := s.requestKratosAdmin(ctx, http.MethodPatch, "/admin/identities/"+url.PathEscape(identityID), http.StatusOK, operations)
		return err
	})
}

// KratosChange is something that the backend has written into an identity.
type KratosChange struct {
	sessions   *SessionHandler
	identityID string
	write      func(context.Context) error
	holds      func(context.Context) (bool, error)
}

// Keep returns when the change has lasted for the time settle, see
// KratosSettleTime. Until then it writes the change again when another one has
// undone it. If endSessions is set, it ends the sessions again and again: a
// sign-in that was running when the change was stored opens one afterwards. With
// an error it is not known whether the change lasts. The change is stored by
// now, so Keep does not end with the request.
func (c KratosChange) Keep(ctx context.Context, settle time.Duration, endSessions bool) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), kratosKeepLimit)
	defer cancel()
	err := AwaitKratosQuiet(ctx, settle, func(ctx context.Context) (bool, error) {
		holds, err := c.holds(ctx)
		if err == nil && !holds {
			err = c.write(ctx)
		}
		if err == nil && endSessions {
			err = c.sessions.revokeKratosSessionsByIdentityID(ctx, c.identityID)
		}
		return !holds, err
	})
	// Not each time: without Hydra the change would not be written again.
	if err == nil && endSessions && c.sessions.SessionsRevoked != nil {
		err = c.sessions.SessionsRevoked(ctx, c.identityID)
	}
	if err != nil {
		return fmt.Errorf("keep a change of an identity: %w", err)
	}
	return nil
}

// sameText tells whether a JSON text is the one in want. It is the only thing
// that is kept of the text.
type sameText struct {
	want string
	same bool
}

func (s *sameText) UnmarshalJSON(raw []byte) error {
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return errors.New("not a text")
	}
	s.same = subtle.ConstantTimeCompare([]byte(text), []byte(s.want)) == 1
	return nil
}

// kratosNamesLeft refuses names that an identity signs in with besides the one
// it should have; want is empty where only their number counts. When a new
// address and another change are stored at the same time, Kratos can keep the
// former name in a second password entry. No request to Kratos takes it away, so
// writing the change again does not help.
func kratosNamesLeft(names []string, want string) error {
	if len(names) > 1 || len(names) == 1 && want != "" && platformIdentity.NormalizeEmail(names[0]) != want {
		return fmt.Errorf("%w: the identity also signs in with another name", errKratosIdentityConflict)
	}
	return nil
}

// kratosPasswordHashIs reports whether hash is what the identity signs in with.
func (s *SessionHandler) kratosPasswordHashIs(ctx context.Context, identityID, hash string) (bool, error) {
	answer, err := s.requestKratosAdmin(ctx, http.MethodGet, "/admin/identities/"+url.PathEscape(identityID)+"?include_credential=password", http.StatusOK, nil)
	if err != nil {
		return false, fmt.Errorf("look at the password: %w", err)
	}
	var identity struct {
		ID          string `json:"id"`
		Credentials struct {
			Password struct {
				Names  []string `json:"identifiers"`
				Config struct {
					Hash sameText `json:"hashed_password"`
				} `json:"config"`
			} `json:"password"`
		} `json:"credentials"`
	}
	identity.Credentials.Password.Config.Hash.want = hash
	// The error of the decoder can quote the answer, so it is not passed on.
	if json.Unmarshal(answer, &identity) != nil || !strings.EqualFold(identity.ID, identityID) {
		return false, fmt.Errorf("%w: the password entry cannot be read", errIdentityProviderUnavailable)
	}
	if !identity.Credentials.Password.Config.Hash.same {
		return false, nil
	}
	return true, kratosNamesLeft(identity.Credentials.Password.Names, "")
}

// kratosEmailIs reports whether email is the address of the identity.
func (s *SessionHandler) kratosEmailIs(ctx context.Context, identityID, email string) (bool, error) {
	identity, err := s.fetchKratosIdentityByID(ctx, identityID)
	if err != nil {
		return false, err
	}
	if platformIdentity.NormalizeEmail(extractKratosIdentityEmail(*identity)) != email {
		return false, nil
	}
	return true, kratosNamesLeft(identity.Credentials.Password.Names, email)
}
