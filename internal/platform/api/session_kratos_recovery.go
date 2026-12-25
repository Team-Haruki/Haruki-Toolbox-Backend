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
	// Confirmed reports that the Toolbox already has Email as the verified
	// address of this account.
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

// FindKratosIdentityForRecovery returns the identity whose current address is
// email. The admin API searches by login name, which an account that only signs
// in with a passkey or a social provider does not have; those are found through
// the Toolbox account.
func (s *SessionHandler) FindKratosIdentityForRecovery(ctx context.Context, email string) (string, error) {
	email = platformIdentity.NormalizeEmail(email)
	identityID, err := s.FindKratosIdentityIDByEmail(ctx, email)
	if err == nil || !(IsKratosIdentityUnmappedError(err) || IsKratosInvalidInputError(err)) || email == "" || s.DBClient == nil {
		return identityID, err
	}
	user, err := s.DBClient.User.Query().
		Where(userSchema.EmailEQ(email), userSchema.KratosIdentityIDNotNil(), userSchema.KratosIdentityIDNEQ("")).
		Select(userSchema.FieldID, userSchema.FieldKratosIdentityID).
		Only(ctx)
	if postgresql.IsNotFound(err) {
		return "", fmt.Errorf("%w: identity not found", errKratosIdentityUnmapped)
	}
	if err != nil {
		return "", fmt.Errorf("%w: look up the account of an address: %v", errUserStoreUnavailable, err)
	}
	identity, err := s.fetchKratosIdentityByID(ctx, *user.KratosIdentityID)
	if err != nil {
		return "", err
	}
	if platformIdentity.NormalizeEmail(extractKratosIdentityEmail(*identity)) != email {
		return "", fmt.Errorf("%w: the account has another address by now", errKratosIdentityUnmapped)
	}
	return identity.ID, nil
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
			account.addressIndex = i
			break
		}
	}
	if s.DBClient == nil {
		return account, nil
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
	// users.email only ever takes verified addresses (see verifiedAddress).
	account.Confirmed = account.Email != "" && platformIdentity.NormalizeEmail(user.Email) == account.Email
	return account, nil
}

// WithdrawKratosVerification makes the address of the account unverified. The
// caller has established that nobody has shown to own it.
func (s *SessionHandler) WithdrawKratosVerification(ctx context.Context, account KratosRecoveryAccount) error {
	if account.IdentityID == "" || account.addressIndex < 0 {
		return fmt.Errorf("%w: the identity has no such address", errKratosInvalidInput)
	}
	address := fmt.Sprintf("/verifiable_addresses/%d", account.addressIndex)
	type operation struct {
		Op    string `json:"op"`
		Path  string `json:"path"`
		Value any    `json:"value"`
	}
	_, err := s.requestKratosAdmin(ctx, http.MethodPatch, "/admin/identities/"+url.PathEscape(account.IdentityID), http.StatusOK, []operation{
		// Kratos knows no "test" operation. Should the address change right
		// now, the new one is unverified and has to be verified again.
		{"replace", address + "/verified", false},
		// A code was sent. "pending" would make Kratos send another one with
		// the next change of the profile.
		{"replace", address + "/status", "sent"},
		{"add", address + "/verified_at", nil},
	})
	if err != nil {
		return fmt.Errorf("withdraw verification: %w", err)
	}
	return nil
}

// requestKratosAdmin sends payload as JSON and returns the answer if it has the
// status want. Its errors name the path and the status only: an answer of the
// recovery endpoints is a credential.
func (s *SessionHandler) requestKratosAdmin(ctx context.Context, method, path string, want int, payload any) ([]byte, error) {
	if strings.TrimSpace(s.KratosAdminURL) == "" {
		return nil, fmt.Errorf("%w: kratos admin url is not configured", errIdentityProviderUnavailable)
	}
	endpoint, err := buildProviderEndpoint(s.KratosAdminURL, path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errIdentityProviderUnavailable, err)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("%w: encode the request: %v", errKratosInvalidInput, err)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return nil, fmt.Errorf("%w: build the request: %v", errIdentityProviderUnavailable, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.kratosHTTPClient().Do(req)
	if err != nil {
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
	case resp.StatusCode >= http.StatusInternalServerError:
		return nil, fmt.Errorf("%w: status %d", errIdentityProviderUnavailable, resp.StatusCode)
	default:
		return nil, fmt.Errorf("%w: status %d", errKratosInvalidInput, resp.StatusCode)
	}
}
