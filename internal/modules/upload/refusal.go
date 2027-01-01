package upload

import (
	"context"
	"errors"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
)

// A program that sends the same refused upload over and over must not fill the
// upload log: of one kind of refusal, meaning the same caller, game account, data
// type, method and cause, refusalLogLimit are recorded in refusalLogWindow. The
// answer stays the same 403 for all of them. It is not a 429, which would tell
// the sender to try again later.
const (
	refusalLogLimit  = 10
	refusalLogWindow = 24 * time.Hour
	// refusalCountTimeout is short: the refused sender waits for it.
	refusalCountTimeout = time.Second
)

// uploadRefusalKind names the cause of an upload that is refused whatever it
// contains (error code upload_not_allowed), and is "" for every other failure.
// The names are internal: only uploadRefusalReason goes to the sender.
func uploadRefusalKind(err error) string {
	switch {
	case errors.Is(err, errUploadDataDeleted): // is an ownership mismatch as well
		return "data_deleted"
	case errors.Is(err, errUploadOwnershipMismatch):
		return "ownership"
	case errors.Is(err, errUploadOwnerBanned):
		return "owner_banned"
	case errors.Is(err, errUploadCNMysekaiDenied):
		return "cn_mysekai"
	}
	return ""
}

// refusalReasonCNMysekai is the public reason of a refused CN MySekai upload.
const refusalReasonCNMysekai = "cn_mysekai_not_allowed"

// uploadRefusalReason is the public reason that goes with upload_not_allowed,
// or "". Only CN MySekai has one, because there the sender can do something else
// than for the others: stop sending this data type. The error code stays the
// same for clients that do not know the reason.
func uploadRefusalReason(err error) string {
	if errors.Is(err, errUploadCNMysekaiDenied) {
		return refusalReasonCNMysekai
	}
	return ""
}

// uploadRefusedData is the updatedData of a refused iOS script upload.
type uploadRefusedData struct {
	Reason string `json:"reason"`
}

func uploadRefusedDataFor(err error) *uploadRefusedData {
	if reason := uploadRefusalReason(err); reason != "" {
		return &uploadRefusedData{Reason: reason}
	}
	return nil
}

// countRefusal says whether this refusal is recorded, and whether it is the last
// one of its kind that is. Without Redis every refusal is recorded.
func countRefusal(ctx context.Context, helper *harukiAPIHelper.HarukiToolboxRouterHelpers, uc *uploadContext, kind string) (record, last bool) {
	if helper == nil || helper.DBManager == nil || helper.DBManager.Redis == nil || helper.DBManager.Redis.Redis == nil {
		return true, false
	}
	actor := ""
	if uc.Attempt != nil {
		actor = uc.Attempt.ActorUserID
	}
	// The sender may be gone already; its refusal still counts.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refusalCountTimeout)
	defer cancel()
	key := harukiRedis.BuildUploadRefusalKey(kind, string(uc.UploadMethod), actor, string(uc.Server), uc.expectedGameUserIDString(), string(uc.DataType))
	// The client waits for an answer as long as its own timeout says, whatever
	// ctx says.
	counter := &harukiRedis.HarukiRedisManager{Redis: helper.DBManager.Redis.Redis.WithTimeout(refusalCountTimeout)}
	count, err := counter.IncrementWithTTL(ctx, key, refusalLogWindow)
	if err != nil {
		return true, false
	}
	return count <= refusalLogLimit, count == refusalLogLimit
}
