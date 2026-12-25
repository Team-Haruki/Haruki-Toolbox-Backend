package upload

import (
	"context"
	"errors"
	"fmt"
	"strings"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"
)

var (
	errUploadOwnershipMismatch = errors.New("upload game account ownership mismatch")
	errUploadOwnerBanned       = errors.New("upload game account owner banned")
	errUploadCNMysekaiDenied   = errors.New("upload cn mysekai denied")
	// errUploadDataDeleted refuses an upload that would bring back what was deleted
	// with the account of its owner. Sending it again changes nothing.
	errUploadDataDeleted = fmt.Errorf("%w: the stored data of this account was deleted", errUploadOwnershipMismatch)
)

func ParseGameAccountSetting(ctx context.Context, db *postgresql.Client, server string, gameUserID string, uploadMethod harukiUtils.UploadMethod, userID *string) (bool, *bool, harukiAPIHelper.HarukiToolboxGameAccountPrivacySettings, *bool, *bool, *string, error) {
	var settings harukiAPIHelper.HarukiToolboxGameAccountPrivacySettings
	record, err := db.GameAccountBinding.
		Query().
		Where(
			gameaccountbinding.ServerEQ(server),
			gameaccountbinding.GameUserIDEQ(gameUserID),
		).
		WithUser().
		Only(ctx)
	if err != nil {
		if postgresql.IsNotFound(err) {
			return false, nil, settings, nil, nil, nil, nil
		}
		return false, nil, settings, nil, nil, nil, err
	}
	var belongs *bool
	var allowCNMysekai *bool
	var userBanned *bool
	var banReason *string
	settings = harukiAPIHelper.HarukiToolboxGameAccountPrivacySettings{
		Suite:     record.Suite,
		Mysekai:   record.Mysekai,
		BindingID: record.ID,
	}
	if record.Edges.User != nil {
		ownerID := strings.TrimSpace(record.Edges.User.ID)
		settings.OwnerID = ownerID
		a := record.Edges.User.AllowCnMysekai
		allowCNMysekai = &a
		banned := record.Edges.User.Banned
		userBanned = &banned
		banReason = record.Edges.User.BanReason
		belongs = deriveUploadOwnership(ownerID, userID, uploadMethod)
	}
	return true, belongs, settings, allowCNMysekai, userBanned, banReason, nil
}

func validateGameAccountBelonging(belongs *bool) error {
	if belongs != nil && !*belongs {
		return errUploadOwnershipMismatch
	}
	return nil
}

func determinePublicAPIPermission(exists bool, dataType harukiUtils.UploadDataType, settings harukiAPIHelper.HarukiToolboxGameAccountPrivacySettings) bool {
	return exists && settings.AllowsPublicAPI(dataType)
}

func validateCNMysekaiAccess(dataType harukiUtils.UploadDataType, server harukiUtils.SupportedDataUploadServer, allowCNMySekai *bool) error {
	if server == harukiUtils.SupportedDataUploadServerCN &&
		(dataType == harukiUtils.UploadDataTypeMysekai || dataType == harukiUtils.UploadDataTypeMysekaiBirthdayParty) {
		if allowCNMySekai != nil && !*allowCNMySekai {
			return errUploadCNMysekaiDenied
		}
	}
	return nil
}

func deriveUploadOwnership(ownerUserID string, currentUserID *string, uploadMethod harukiUtils.UploadMethod) *bool {
	ownerUserID = strings.TrimSpace(ownerUserID)
	if ownerUserID == "" {
		return nil
	}
	if currentUserID == nil {
		if allowAnonymousBoundAccountUpload(uploadMethod) {
			return nil
		}
		owned := false
		return &owned
	}
	owned := strings.TrimSpace(*currentUserID) == ownerUserID
	return &owned
}

func allowAnonymousBoundAccountUpload(uploadMethod harukiUtils.UploadMethod) bool {
	switch uploadMethod {
	case harukiUtils.UploadMethodIOSProxy, harukiUtils.UploadMethodInherit, harukiUtils.UploadMethodHarukiProxy, harukiUtils.UploadMethodInternal:
		return true
	default:
		return false
	}
}
