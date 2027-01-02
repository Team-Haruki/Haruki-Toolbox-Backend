package api

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	platformIdentity "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/identity"

	json "encoding/json/v2"
)

// KratosMail is a mail that Kratos itself has made, such as its code to verify
// an address. What the backend mails is not among them.
type KratosMail struct {
	// Template names the kind, such as verification_code_valid.
	Template string `json:"template_type"`
	// Status is queued, processing, sent (the mail server took it) or abandoned.
	Status string `json:"status"`
	// CreatedAt is only right while Kratos runs in UTC, as its image does: it
	// stores its local time and calls it UTC.
	CreatedAt time.Time `json:"created_at"`
}

// KratosMails returns the address of the identity and the latest mails that
// Kratos has made for it, the newest first and limit at most. Mails to an
// earlier address are not among them.
//
// Kratos hides the text and the subject of a mail unless it runs with --dev. They
// are not read from its answer, and no error quotes the answer or the address.
func (s *SessionHandler) KratosMails(ctx context.Context, identityID string, limit int) (address string, mails []KratosMail, err error) {
	if identityID == "" {
		return "", nil, fmt.Errorf("%w: empty identity id", errKratosInvalidInput)
	}
	answer, err := s.requestKratosAdmin(ctx, http.MethodGet, "/admin/identities/"+url.PathEscape(identityID), http.StatusOK, nil)
	if err != nil {
		return "", nil, fmt.Errorf("get the address of an identity: %w", err)
	}
	var identity kratosIdentityRecord
	if json.Unmarshal(answer, &identity) != nil {
		return "", nil, fmt.Errorf("%w: the identity cannot be read", errIdentityProviderUnavailable)
	}
	address = platformIdentity.NormalizeEmail(extractKratosIdentityEmail(identity))
	if address == "" {
		return "", nil, nil
	}
	answer, err = s.requestKratosAdmin(ctx, http.MethodGet, "/admin/courier/messages?recipient="+url.QueryEscape(address)+"&page_size="+strconv.Itoa(limit), http.StatusOK, nil)
	if err != nil {
		return address, nil, fmt.Errorf("list the mails of Kratos: %w", err)
	}
	if json.Unmarshal(answer, &mails) != nil {
		return address, nil, fmt.Errorf("%w: the list of mails cannot be read", errIdentityProviderUnavailable)
	}
	return address, mails, nil
}
