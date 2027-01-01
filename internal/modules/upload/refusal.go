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
// The names are internal: only uploadFailureReason goes to the sender.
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
