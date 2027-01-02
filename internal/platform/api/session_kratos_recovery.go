package api

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	platformIdentity "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/identity"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
)

// KratosRecovery is an account recovery that the backend began through the
// admin API. It is meant for the mailbox of the account only: FlowID is as
// secret as Code, because whoever knows it can try codes. Neither goes into an
// answer, an error or a log line.
type KratosRecovery struct {
	FlowID string
	// Link opens the recovery page with this flow.
	Link      string
	Code      string
	ExpiresAt time.Time
}

// KratosRecoveryAccount is the account a recovery is about.
type KratosRecoveryAccount struct {
	IdentityID string
	// UserID is empty while no Toolbox account belongs to the identity.
	UserID string
	Email  string
	// Verified is the mark that Email has in Kratos. Kratos also sets it for a
	// recovery code of its own, before the backend has a say.
	Verified bool
	// Confirmed reports that the Toolbox already has Email as the address of
	// this account. It only takes verified ones, but accounts from before Kratos
	// came with theirs.
	Confirmed bool

	addressIndex int
}

// CreateKratosRecovery begins a recovery of the identity. Its link and code
// work until lifetime is over, whatever else is begun in the meantime.
func (s *SessionHandler) CreateKratosRecovery(ctx context.Context, identityID string, lifetime time.Duration) (KratosRecovery, error) {
	identityID = strings.TrimSpace(identityID)
	if identityID == "" {
		return KratosRecovery{}, fmt.Errorf("%w: empty identity id", errKratosInvalidInput)
	}
	body, err := s.requestKratosAdmin(ctx, http.MethodPost, "/admin/recovery/code", http.StatusCreated, map[string]string{
		"identity_id": identityID,
		"expires_in":  lifetime.String(),
		"flow_type":   "browser",
	})
	if err != nil {
		return KratosRecovery{}, fmt.Errorf("create recovery code: %w", err)
	}
	var created struct {
		Link      string    `json:"recovery_link"`
		Code      string    `json:"recovery_code"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	// The errors below name what is missing and never quote the answer.
	if json.Unmarshal(body, &created) != nil {
		return KratosRecovery{}, fmt.Errorf("%w: the recovery code answer is not valid JSON", errIdentityProviderUnavailable)
	}
	link, err := url.Parse(created.Link)
	if err != nil || created.Code == "" || link.Query().Get("flow") == "" {
		return KratosRecovery{}, fmt.Errorf("%w: the recovery code answer is incomplete", errIdentityProviderUnavailable)
	}
	return KratosRecovery{
		FlowID:    link.Query().Get("flow"),
		Link:      created.Link,
		Code:      created.Code,
		ExpiresAt: created.ExpiresAt,
	}, nil
}

// KratosRecoveryAccountByID returns the account of the identity. When the
// Toolbox database cannot be asked, the account comes back with the error and
// without anything the database would have said.
func (s *SessionHandler) KratosRecoveryAccountByID(ctx context.Context, identityID string) (KratosRecoveryAccount, error) {
	identity, err := s.fetchKratosIdentityByID(ctx, identityID)
	if err != nil {
		return KratosRecoveryAccount{}, err
	}
	account := KratosRecoveryAccount{
		IdentityID:   identity.ID,
		Email:        platformIdentity.NormalizeEmail(extractKratosIdentityEmail(*identity)),
		addressIndex: -1,
	}
	for i, address := range identity.VerifiableAddresses {
		if platformIdentity.NormalizeEmail(address.Value) == account.Email {
			account.addressIndex, account.Verified = i, address.Verified
			break
		}
	}
	if s.DBClient == nil {
		return account, fmt.Errorf("%w: no database", errUserStoreUnavailable)
	}
	user, err := s.DBClient.User.Query().
		Where(userSchema.KratosIdentityIDEQ(identity.ID)).
		Select(userSchema.FieldID, userSchema.FieldEmail).
		Only(ctx)
	if postgresql.IsNotFound(err) {
		return account, nil
	}
	if err != nil {
		return account, fmt.Errorf("%w: look up the account of an identity: %v", errUserStoreUnavailable, err)
	}
	account.UserID = user.ID
	account.Confirmed = account.Email != "" && platformIdentity.NormalizeEmail(user.Email) == account.Email
	return account, nil
}

// SetKratosVerification marks the address of the account as verified, or takes
// the mark back. The caller has established who owns the address.
//
// The patch names the address because the identity may get another one at any
// moment. Kratos then drops the entry that is not the address in the traits, so
// the new one never gets the mark.
func (s *SessionHandler) SetKratosVerification(ctx context.Context, account KratosRecoveryAccount, verified bool) error {
	if account.IdentityID == "" || account.addressIndex < 0 {
		return fmt.Errorf("%w: the identity has no such address", errKratosInvalidInput)
	}
	// Unverified: a code was sent. "pending" would make Kratos send another one
	// with the next change of the profile.
	status, at := "sent", any(nil)
	if verified {
		status, at = "completed", time.Now().UTC()
	}
	address := fmt.Sprintf("/verifiable_addresses/%d/", account.addressIndex)
	type operation struct {
		Op    string `json:"op"` // Kratos knows add, remove and replace
		Path  string `json:"path"`
		Value any    `json:"value"`
	}
	err := s.patchKratosIdentity(ctx, account.IdentityID, []operation{
		{"replace", address + "value", account.Email},
		{"replace", address + "verified", verified},
		{"replace", address + "status", status},
		{"add", address + "verified_at", at},
	})
	if err != nil {
		return fmt.Errorf("set verification to %t: %w", verified, err)
	}
	return nil
}

// RevokeOtherKratosSessions ends every session of the identity but keepSessionID.
// Kratos lists the sessions in pages, so it goes on until no other one is active.
func (s *SessionHandler) RevokeOtherKratosSessions(ctx context.Context, identityID, keepSessionID string) error {
	for {
		body, err := s.requestKratosAdmin(ctx, http.MethodGet, "/admin/identities/"+url.PathEscape(identityID)+"/sessions?active=true&per_page=100", http.StatusOK, nil)
		if err != nil {
			return fmt.Errorf("list the sessions of an identity: %w", err)
		}
		var sessions []kratosAdminSessionRecord
		if json.Unmarshal(body, &sessions) != nil {
			return fmt.Errorf("%w: the list of sessions is not valid JSON", errIdentityProviderUnavailable)
		}
		ended := 0
		for _, session := range sessions {
			if session.ID == keepSessionID {
				continue
			}
			if err := s.RevokeKratosSessionByID(ctx, session.ID); err == nil {
				ended++
			} else if !IsKratosSessionNotFoundError(err) {
				return err
			}
		}
		if ended == 0 {
			return nil
		}
	}
}

// requestKratosAdmin sends payload as JSON, unless it is nil, and returns the
// answer if it has the status want. path may end with a query. Its errors name
// the path and the status only: an answer of the recovery endpoints is a
// credential, and one about an identity can contain the hash of a password.
func (s *SessionHandler) requestKratosAdmin(ctx context.Context, method, path string, want int, payload any) ([]byte, error) {
	if strings.TrimSpace(s.KratosAdminURL) == "" {
		return nil, fmt.Errorf("%w: kratos admin url is not configured", errIdentityProviderUnavailable)
	}
	path, query, _ := strings.Cut(path, "?")
	endpoint, err := buildProviderEndpoint(s.KratosAdminURL, path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errIdentityProviderUnavailable, err)
	}
	var encoded []byte
	if payload != nil {
		if encoded, err = json.Marshal(payload); err != nil {
			return nil, fmt.Errorf("%w: encode the request: %v", errKratosInvalidInput, err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return nil, fmt.Errorf("%w: build the request: %v", errIdentityProviderUnavailable, err)
	}
	req.URL.RawQuery = query
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.kratosHTTPClient().Do(req)
	if err != nil {
		// The error of the client names the whole URL, and a query can hold an
		// address.
		if failed, ok := errors.AsType[*url.Error](err); ok {
			err = failed.Err
		}
		return nil, errors.Join(errIdentityProviderUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%w: read the answer: %v", errIdentityProviderUnavailable, err)
	}
	switch {
	case resp.StatusCode == want:
		return body, nil
	case resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("%w: status 404", errKratosIdentityUnmapped)
	case resp.StatusCode == http.StatusConflict:
		return nil, fmt.Errorf("%w: status 409", errKratosIdentityConflict)
	case resp.StatusCode >= http.StatusInternalServerError:
		return nil, fmt.Errorf("%w: status %d", errIdentityProviderUnavailable, resp.StatusCode)
	default:
		return nil, fmt.Errorf("%w: status %d", errKratosInvalidInput, resp.StatusCode)
	}
}
