package api

import (
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/ent/toolbox/schema"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsoncodec"
)

type HarukiToolboxGameAccountPrivacySettings struct {
	Suite     *schema.SuiteDataPrivacySettings   `json:"suite"`
	Mysekai   *schema.MysekaiDataPrivacySettings `json:"mysekai"`
	BindingID int                                `json:"-"`
	OwnerID   string                             `json:"-"`
}

func (s HarukiToolboxGameAccountPrivacySettings) AllowsPublicAPI(dataType utils.UploadDataType) bool {
	switch dataType {
	case utils.UploadDataTypeSuite:
		return s.Suite != nil && s.Suite.AllowPublicApi
	case utils.UploadDataTypeMysekai, utils.UploadDataTypeMysekaiBirthdayParty:
		return s.Mysekai != nil && s.Mysekai.AllowPublicApi
	default:
		return false
	}
}

type SocialPlatform string

const (
	SocialPlatformQQ       SocialPlatform = "qq"
	SocialPlatformQQBot    SocialPlatform = "qqbot"
	SocialPlatformDiscord  SocialPlatform = "discord"
	SocialPlatformTelegram SocialPlatform = "telegram"
)

type RegisterPayload struct {
	Name            string `json:"name"`
	Email           string `json:"email"`
	Password        string `json:"password"`
	OneTimePassword string `json:"oneTimePassword"`
	ChallengeToken  string `json:"challengeToken"`
}

type LoginPayload struct {
	Email          string `json:"email"`
	Password       string `json:"password"`
	ChallengeToken string `json:"challengeToken"`
}

type SendResetPasswordPayload struct {
	Email          string `json:"email"`
	ChallengeToken string `json:"challengeToken"`
}

type ResetPasswordPayload struct {
	Email         string `json:"email"`
	OneTimeSecret string `json:"oneTimeSecret"`
	Password      string `json:"password"`
}

type ChangePasswordPayload struct {
	OldPassword string `json:"oldPassword"`
	NewPassword string `json:"newPassword"`
}

type SendEmailPayload struct {
	Email          string `json:"email"`
	ChallengeToken string `json:"challengeToken"`
}

type VerifyEmailPayload struct {
	Email           string `json:"email"`
	OneTimePassword string `json:"oneTimePassword"`
}

type SendQQMailPayload struct {
	QQ             string `json:"qq"`
	ChallengeToken string `json:"challengeToken"`
}

type VerifyQQMailPayload struct {
	QQ              string `json:"qq"`
	OneTimePassword string `json:"oneTimePassword"`
}

type GenerateSocialPlatformCodePayload struct {
	Platform SocialPlatform `json:"platform"`
	UserID   string         `json:"userId"`
}

type UpdateProfilePayload struct {
	AvatarBase64 *string `json:"avatarBase64"`
}

type AuthorizeSocialPlatformPayload struct {
	Platform              string `json:"platform"`
	UserID                string `json:"userId"`
	Comment               string `json:"comment"`
	AllowFastVerification bool   `json:"allowFastVerification"`
}

type GameAccountBindingPayload struct {
	Server  utils.SupportedDataUploadServer    `json:"server"`
	UserID  string                             `json:"userId"`
	Suite   *schema.SuiteDataPrivacySettings   `json:"suite"`
	MySekai *schema.MysekaiDataPrivacySettings `json:"mysekai"`
}

// SubmittedSwitches is one sharing switch object of a binding write. Sent tells
// an explicit null, which turns every switch in it off, from an object that was
// left out, which on an existing binding changes nothing.
type SubmittedSwitches[T any] struct {
	Sent  bool
	Value *T
}

// SubmitSwitches is a submitted object with the given switches.
func SubmitSwitches[T any](value T) SubmittedSwitches[T] {
	return SubmittedSwitches[T]{Sent: true, Value: &value}
}

func (s *SubmittedSwitches[T]) UnmarshalJSON(raw []byte) error {
	*s = SubmittedSwitches[T]{Sent: true}
	return jsoncodec.Unmarshal(raw, &s.Value)
}

// Over returns what is stored once the write is done, given what was before.
func (s SubmittedSwitches[T]) Over(stored *T) *T {
	if s.Sent {
		return s.Value
	}
	return stored
}

// CreateGameAccountBindingPayload is the body of the user's and the admin's
// binding writes. On an existing binding, a switch object that is left out stays
// as it is; one that is present replaces the stored object, so its missing
// switches turn off, and null turns all of them off.
type CreateGameAccountBindingPayload struct {
	Suite   SubmittedSwitches[schema.SuiteDataPrivacySettings]   `json:"suite"`
	MySekai SubmittedSwitches[schema.MysekaiDataPrivacySettings] `json:"mysekai"`
	// Only the user's PATCH reads it: when set, it marks (true) or unmarks
	// (false) this binding as the user's global default account. Both PUT routes
	// ignore it; an account they add or verify becomes the default when the user
	// has none.
	IsDefault *bool `json:"isDefault"`
}

type RegisterOrLoginSuccessResponse struct {
	Status   int                   `json:"status"`
	Message  string                `json:"message"`
	UserData HarukiToolboxUserData `json:"userData"`
}

type HarukiToolboxUserData struct {
	Name                        *string                        `json:"name,omitzero"`
	UserID                      *string                        `json:"userId,omitzero"`
	Role                        *string                        `json:"role,omitzero"`
	AvatarPath                  *string                        `json:"avatarPath,omitzero"`
	AllowCNMysekai              *bool                          `json:"allowCNMysekai,omitzero"`
	IOSUploadCode               *string                        `json:"iosUploadCode,omitzero"`
	EmailInfo                   *EmailInfo                     `json:"emailInfo,omitzero"`
	SocialPlatformInfo          *SocialPlatformInfo            `json:"socialPlatformInfo,omitzero"`
	AuthorizeSocialPlatformInfo *[]AuthorizeSocialPlatformInfo `json:"authorizeSocialPlatformInfo,omitzero"`
	GameAccountBindings         *[]GameAccountBinding          `json:"gameAccountBindings,omitzero"`
	SessionToken                *string                        `json:"sessionToken,omitzero"`
}

type EmailInfo struct {
	Email    string `json:"email"`
	Verified bool   `json:"verified"`
}

type SocialPlatformInfo struct {
	Platform string `json:"platform"`
	UserID   string `json:"userId"`
	Verified bool   `json:"verified"`
}

type HarukiBotVerifySocialPlatformPayload struct {
	Platform        SocialPlatform `json:"platform"`
	UserID          string         `json:"userId"`
	OneTimePassword string         `json:"oneTimePassword"`
}

type AuthorizeSocialPlatformInfo struct {
	PlatformID            int    `json:"platformId"`
	Platform              string `json:"platform"`
	UserID                string `json:"userId"`
	Comment               string `json:"comment"`
	AllowFastVerification bool   `json:"allowFastVerification"`
}

type GameAccountBinding struct {
	Server    utils.SupportedDataUploadServer    `json:"server"`
	UserID    string                             `json:"userId"`
	Verified  bool                               `json:"verified"`
	IsDefault bool                               `json:"isDefault"`
	Suite     *schema.SuiteDataPrivacySettings   `json:"suite,omitzero"`
	Mysekai   *schema.MysekaiDataPrivacySettings `json:"mysekai,omitzero"`
}

type GenerateSocialPlatformCodeResponse struct {
	Status          int    `json:"status"`
	Message         string `json:"message"`
	StatusToken     string `json:"statusToken"`
	OneTimePassword string `json:"oneTimePassword"`
}

type GenerateGameAccountCodeResponse struct {
	Status          int    `json:"status"`
	Message         string `json:"message"`
	OneTimePassword string `json:"oneTimePassword"`
}
