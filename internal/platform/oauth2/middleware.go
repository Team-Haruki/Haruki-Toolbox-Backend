package oauth2

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	platformAuthHeader "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/authheader"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsonvalue"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

type hydraIntrospectionResponse struct {
	Active   bool     `json:"active"`
	Subject  string   `json:"sub"`
	Username string   `json:"username"`
	ClientID string   `json:"client_id"`
	Scope    string   `json:"scope"`
	Audience []string `json:"aud"`
	TokenUse string   `json:"token_use"`
	Exp      int64    `json:"exp"`
	Nbf      int64    `json:"nbf"`
	Iat      int64    `json:"iat"`
	// Ext is session.access_token of the consent; decoded leniently by
	// introspectionDeviceLabel so an unexpected shape never fails bearer auth.
	Ext jsontext.Value `json:"ext"`
}

// ClientActiveChecker, when provided, is consulted during bearer-token
// authentication to reject tokens issued to a client that has since been
// disabled (so disabling a client revokes its access even before its tokens
// expire).
type ClientActiveChecker func(ctx context.Context, clientID string) (bool, error)

type hydraIntrospectionError struct {
	Status  int
	Message string
}

type oauth2BearerAuthResult struct {
	Subject     string
	UserID      string
	IdentityID  string
	ClientID    string
	Scopes      []string
	Audience    []string
	Exp         int64
	Iat         int64
	DeviceLabel string
}

type oauth2BearerAuthFailure struct {
	Status    int
	ErrorCode string
	Message   string
	Scope     string
}

func (e *hydraIntrospectionError) Error() string {
	return fmt.Sprintf("hydra introspection failed with status %d: %s", e.Status, e.Message)
}

func escapeBearerAuthParam(v string) string {
	replacer := strings.NewReplacer("\\", "\\\\", "\"", "\\\"")
	return replacer.Replace(v)
}

func buildBearerChallenge(errorCode, description, scope string) string {
	parts := []string{`Bearer realm="haruki-toolbox"`}
	if errorCode != "" {
		parts = append(parts, fmt.Sprintf(`error="%s"`, escapeBearerAuthParam(errorCode)))
	}
	if description != "" {
		parts = append(parts, fmt.Sprintf(`error_description="%s"`, escapeBearerAuthParam(description)))
	}
	if scope != "" {
		parts = append(parts, fmt.Sprintf(`scope="%s"`, escapeBearerAuthParam(scope)))
	}
	return strings.Join(parts, ", ")
}

func VerifyOAuth2Token(hydraConfig *HydraConfig, db *postgresql.Client, requiredScope string, clientActiveChecker ClientActiveChecker) fiber.Handler {
	return func(c fiber.Ctx) error {
		result, authFailure := authenticateOAuth2BearerToken(c, hydraConfig, db, requiredScope, clientActiveChecker)
		if authFailure != nil {
			return respondOAuth2BearerError(c, authFailure)
		}
		applyOAuth2BearerAuthLocals(c, result)
		return c.Next()
	}
}

func respondOAuth2BearerError(c fiber.Ctx, failure *oauth2BearerAuthFailure) error {
	if failure == nil {
		return nil
	}
	if failure.Status == fiber.StatusUnauthorized || failure.ErrorCode != "" || failure.Scope != "" {
		c.Set("WWW-Authenticate", buildBearerChallenge(failure.ErrorCode, failure.Message, failure.Scope))
	}
	return c.Status(failure.Status).JSON(fiber.Map{
		"status":  failure.Status,
		"message": failure.Message,
	})
}

func applyOAuth2BearerAuthLocals(c fiber.Ctx, result *oauth2BearerAuthResult) {
	if result == nil {
		return
	}
	c.Locals("userID", strings.TrimSpace(result.UserID))
	if identityID := strings.TrimSpace(result.IdentityID); identityID != "" {
		c.Locals("identityID", identityID)
	}
	c.Locals("oauth2ClientID", result.ClientID)
	c.Locals("oauth2Scopes", result.Scopes)
}

func authenticateOAuth2BearerToken(c fiber.Ctx, hydraConfig *HydraConfig, db *postgresql.Client, requiredScope string, clientActiveChecker ClientActiveChecker) (*oauth2BearerAuthResult, *oauth2BearerAuthFailure) {
	tokenStr, ok := platformAuthHeader.ExtractBearerToken(c.Get("Authorization"))
	if !ok {
		return nil, &oauth2BearerAuthFailure{Status: fiber.StatusUnauthorized, Message: "missing or invalid authorization header"}
	}
	result, failure := authenticateOAuth2AccessToken(c.Context(), hydraConfig, db, tokenStr, requiredScope, clientActiveChecker)
	if failure != nil {
		return nil, failure
	}
	if len(result.Audience) > 0 && (hydraConfig.resourceAudience == "" || !slices.Contains(result.Audience, hydraConfig.resourceAudience)) {
		return nil, &oauth2BearerAuthFailure{Status: fiber.StatusUnauthorized, ErrorCode: "invalid_token", Message: "token audience does not include this API"}
	}
	return result, nil
}

// bearerCheckTimeout bounds the two Hydra requests and the user lookup of one
// check together. Out of time, the check answers 503.
const bearerCheckTimeout = 5 * time.Second

// authenticateOAuth2AccessToken validates an access token through Hydra admin
// introspection: active, an access token (not a refresh token), unexpired, a
// subject that resolves to a local user who is not banned, and a client that
// is still enabled. Each caller also checks its own resource audience.
func authenticateOAuth2AccessToken(ctx context.Context, hydraConfig *HydraConfig, db *postgresql.Client, tokenStr, requiredScope string, clientActiveChecker ClientActiveChecker) (*oauth2BearerAuthResult, *oauth2BearerAuthFailure) {
	ctx, cancel := context.WithTimeout(ctx, bearerCheckTimeout)
	defer cancel()
	introspection, err := introspectHydraToken(ctx, hydraConfig, tokenStr)
	if err != nil {
		harukiLogger.Errorf("OAuth2 introspection failed: %v", err)
		return nil, &oauth2BearerAuthFailure{Status: fiber.StatusServiceUnavailable, Message: "oauth2 introspection unavailable"}
	}
	if !introspection.Active {
		return nil, &oauth2BearerAuthFailure{Status: fiber.StatusUnauthorized, ErrorCode: "invalid_token", Message: "invalid or expired token"}
	}
	// Pin the token type: only access tokens may authenticate API calls (reject a
	// refresh token presented as a bearer token).
	if introspection.TokenUse != "access_token" {
		return nil, &oauth2BearerAuthFailure{Status: fiber.StatusUnauthorized, ErrorCode: "invalid_token", Message: "invalid token type"}
	}

	subject := strings.TrimSpace(introspection.Subject)
	if subject == "" {
		subject = strings.TrimSpace(introspection.Username)
	}
	if subject == "" {
		return nil, &oauth2BearerAuthFailure{Status: fiber.StatusUnauthorized, ErrorCode: "invalid_token", Message: "token subject is missing"}
	}

	now := time.Now().Unix()
	if introspection.Exp > 0 && now >= introspection.Exp {
		return nil, &oauth2BearerAuthFailure{Status: fiber.StatusUnauthorized, ErrorCode: "invalid_token", Message: "token expired"}
	}
	if introspection.Nbf > 0 && now < introspection.Nbf {
		return nil, &oauth2BearerAuthFailure{Status: fiber.StatusUnauthorized, ErrorCode: "invalid_token", Message: "token not active yet"}
	}

	resolvedUserID, resolvedIdentityID, subjectErr := resolveOAuth2BearerSubject(ctx, db, subject)
	if subjectErr != nil {
		if fErr, ok := subjectErr.(*fiber.Error); ok {
			if fErr.Code == fiber.StatusUnauthorized {
				return nil, &oauth2BearerAuthFailure{Status: fiber.StatusUnauthorized, ErrorCode: "invalid_token", Message: fErr.Message}
			}
			return nil, &oauth2BearerAuthFailure{Status: fErr.Code, Message: fErr.Message}
		}
		return nil, &oauth2BearerAuthFailure{Status: fiber.StatusServiceUnavailable, Message: "oauth2 subject validation unavailable"}
	}

	clientID := strings.TrimSpace(introspection.ClientID)
	if clientID == "" {
		return nil, &oauth2BearerAuthFailure{Status: fiber.StatusUnauthorized, ErrorCode: "invalid_token", Message: "token client is missing"}
	}

	// Reject tokens issued to a client that has since been disabled.
	if clientActiveChecker != nil {
		active, err := clientActiveChecker(ctx, clientID)
		if err != nil {
			harukiLogger.Errorf("OAuth2 client active check failed: %v", err)
			return nil, &oauth2BearerAuthFailure{Status: fiber.StatusServiceUnavailable, Message: "oauth2 client validation unavailable"}
		}
		if !active {
			return nil, &oauth2BearerAuthFailure{Status: fiber.StatusUnauthorized, ErrorCode: "invalid_token", Message: "client disabled"}
		}
	}

	scopes := parseHydraScopeList(introspection.Scope)
	if requiredScope != "" && !HasScope(scopes, requiredScope) {
		return nil, &oauth2BearerAuthFailure{Status: fiber.StatusForbidden, ErrorCode: "insufficient_scope", Message: "insufficient scope", Scope: requiredScope}
	}

	return &oauth2BearerAuthResult{
		Subject:     subject,
		UserID:      resolvedUserID,
		IdentityID:  resolvedIdentityID,
		ClientID:    clientID,
		Scopes:      scopes,
		Audience:    introspection.Audience,
		Exp:         introspection.Exp,
		Iat:         introspection.Iat,
		DeviceLabel: introspectionDeviceLabel(introspection.Ext),
	}, nil
}

// introspectionDeviceLabel returns ext.device_label when it is a JSON string,
// and "" for any other or missing value.
func introspectionDeviceLabel(ext jsontext.Value) string {
	if len(ext) == 0 {
		return ""
	}
	var decoded struct {
		DeviceLabel jsontext.Value `json:"device_label"`
	}
	if err := json.Unmarshal(ext, &decoded); err != nil || len(decoded.DeviceLabel) == 0 {
		return ""
	}
	var label string
	if err := json.Unmarshal(decoded.DeviceLabel, &label); err != nil {
		return ""
	}
	return strings.TrimSpace(label)
}

func resolveOAuth2BearerSubject(ctx context.Context, db *postgresql.Client, subject string) (string, string, error) {
	subject = strings.TrimSpace(subject)
	if subject == "" {
		return "", "", fiber.NewError(fiber.StatusUnauthorized, "token subject is invalid")
	}
	if db == nil {
		return subject, subject, nil
	}

	dbUser, err := db.User.Query().
		Where(userSchema.KratosIdentityIDEQ(subject)).
		Select(userSchema.FieldID, userSchema.FieldBanned, userSchema.FieldKratosIdentityID).
		Only(ctx)
	if err == nil {
		if dbUser.Banned {
			return "", "", fiber.NewError(fiber.StatusUnauthorized, "token subject is invalid")
		}
		identityID := subject
		if dbUser.KratosIdentityID != nil && strings.TrimSpace(*dbUser.KratosIdentityID) != "" {
			identityID = strings.TrimSpace(*dbUser.KratosIdentityID)
		}
		return strings.TrimSpace(dbUser.ID), identityID, nil
	}
	if err != nil && !postgresql.IsNotFound(err) {
		harukiLogger.Errorf("OAuth2 subject validation failed by kratos identity id: %v", err)
		return "", "", fiber.NewError(fiber.StatusServiceUnavailable, "oauth2 subject validation unavailable")
	}

	dbUser, err = db.User.Query().
		Where(userSchema.IDEQ(subject)).
		Select(userSchema.FieldID, userSchema.FieldBanned, userSchema.FieldKratosIdentityID).
		Only(ctx)
	if err != nil {
		if postgresql.IsNotFound(err) {
			return "", "", fiber.NewError(fiber.StatusUnauthorized, "token subject is invalid")
		}
		harukiLogger.Errorf("OAuth2 subject validation failed by local user id: %v", err)
		return "", "", fiber.NewError(fiber.StatusServiceUnavailable, "oauth2 subject validation unavailable")
	}
	if dbUser.Banned {
		return "", "", fiber.NewError(fiber.StatusUnauthorized, "token subject is invalid")
	}
	identityID := subject
	if dbUser.KratosIdentityID != nil && strings.TrimSpace(*dbUser.KratosIdentityID) != "" {
		identityID = strings.TrimSpace(*dbUser.KratosIdentityID)
	}
	return strings.TrimSpace(dbUser.ID), identityID, nil
}

func parseHydraScopeList(scopeRaw string) []string {
	return strings.Fields(strings.TrimSpace(scopeRaw))
}

func introspectHydraToken(ctx context.Context, hydraConfig *HydraConfig, token string) (*hydraIntrospectionResponse, error) {
	targetURL, err := hydraConfig.AdminEndpoint("/admin/oauth2/introspect")
	if err != nil {
		return nil, err
	}

	form := url.Values{}
	form.Set("token", token)
	form.Set("token_type_hint", "access_token")

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewBufferString(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("failed to build introspection request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if clientID, clientSecret := hydraConfig.ClientCredentials(); clientID != "" {
		req.SetBasicAuth(clientID, clientSecret)
	}

	resp, err := hydraConfig.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to call hydra introspection endpoint: %w", err)
	}
	defer func(body io.ReadCloser) {
		_ = body.Close()
	}(resp.Body)

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read hydra introspection response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		message := http.StatusText(resp.StatusCode)
		var parsed map[string]any
		if err := json.Unmarshal(respBody, &parsed); err == nil {
			for _, key := range []string{"error_description", "message", "error"} {
				if value := strings.TrimSpace(stringifyAny(parsed[key])); value != "" {
					message = value
					break
				}
			}
		}
		return nil, &hydraIntrospectionError{Status: resp.StatusCode, Message: message}
	}

	var parsed hydraIntrospectionResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("failed to decode hydra introspection payload: %w", err)
	}
	return &parsed, nil
}

func stringifyAny(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case jsonvalue.Number:
		return typed.String()
	case fmt.Stringer:
		return typed.String()
	case float64:
		if typed == float64(int64(typed)) {
			return strconv.FormatInt(int64(typed), 10)
		}
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case int:
		return strconv.Itoa(typed)
	case int64:
		return strconv.FormatInt(typed, 10)
	case bool:
		if typed {
			return "true"
		}
		return "false"
	default:
		return ""
	}
}

// AuthenticateUploadRequest validates a bearer without advancing the Fiber chain.
// Upload adapters use it both at admission and immediately before persistence.
func AuthenticateUploadRequest(c fiber.Ctx, cfg *HydraConfig, db *postgresql.Client, checker ClientActiveChecker) error {
	if cfg == nil || checker == nil {
		return fiber.NewError(503, "oauth2 upload unavailable")
	}
	result, failure := authenticateOAuth2BearerToken(c, cfg, db, ScopeGameDataWrite, checker)
	if failure != nil {
		c.Set("WWW-Authenticate", buildBearerChallenge(failure.ErrorCode, failure.Message, failure.Scope))
		return fiber.NewError(failure.Status, failure.Message)
	}
	applyOAuth2BearerAuthLocals(c, result)
	return nil
}
