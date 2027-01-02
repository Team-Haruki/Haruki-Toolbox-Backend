package usersocial

import (
	"context"
	"errors"
	"time"

	userCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailnotify"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailtemplate"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/socialplatforminfo"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	harukiSMTP "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"

	"github.com/gofiber/fiber/v3"
)

// qqMoveInterval is how long a number that moved stays where it is, so that two
// people who both read its mailbox cannot take it from each other all the time.
const qqMoveInterval = 30 * 24 * time.Hour

// What the page is told about a number that another account has. Nothing here may
// say more about that account than that an administrator is needed.
const (
	// The same request with confirmMove moves the number.
	codeQQBoundElsewhere = "qq_bound_elsewhere"
	// The address of the account does not move a number, a new code does.
	codeQQMoveNeedsCode = "qq_move_needs_code"
	// The user has another social account linked.
	codeQQUnlinkFirst = "qq_unlink_first"
	// Only an administrator can move it.
	codeQQMoveNeedsAdmin = "qq_move_needs_admin"
)

var (
	errQQReplacement   = errors.New("unlink the existing social account before binding a different QQ number")
	errNoticeQueueFull = errors.New("the QQ number cannot be moved right now, try again later")
)

// qqTakenError refuses a QQ number that another account has.
type qqTakenError struct {
	code string
	// needsAdmin is why only an administrator can move it, for the audit log.
	needsAdmin string
}

func (*qqTakenError) Error() string { return "QQ binding already exists" }

// qqTakenData is the updatedData of the answer to a qqTakenError.
type qqTakenData struct {
	Code string `json:"code"`
	// CanMove says that the same request with confirmMove moves the number.
	CanMove bool `json:"canMove"`
}

// movedQQ is what the audit log says about a number that changed hands.
type movedQQ struct {
	previousOwner string
	deletedGrants int
}

var sendQQMovedMail = func(client *harukiSMTP.HarukiSMTPClient, address string, message harukiSMTP.Message) error {
	return client.SendMessage([]string{address}, message, "")
}

// linkQQ links a QQ number that the user has proved to be theirs. It answers a
// number of another account with a *qqTakenError. With move set it takes the
// number from that account instead where the rules allow it, and returns whose it
// was; the caller has then seen a code that was mailed to the number just now.
func linkQQ(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, userID, qq string, move bool) (*movedQQ, error) {
	db := apiHelper.DBManager.DB
	previousOwner := ""
	if move {
		// Both locks are taken together, so the other user has to be known first.
		// What counts is read again under the locks.
		link, err := qqLink(ctx, db, qq)
		if err != nil {
			return nil, err
		}
		if link != nil {
			previousOwner = link.UserSocialPlatformInfo
		}
	}
	release, err := db.LockUserMutations(ctx, userID, previousOwner)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := userCoreModule.EnsureNotBanned(ctx, db, userID); err != nil {
		return nil, err
	}

	link, err := qqLink(ctx, db, qq)
	if err != nil {
		return nil, err
	}
	if link == nil {
		createErr := createQQLink(ctx, db, userID, qq)
		if !postgresql.IsConstraintError(createErr) {
			return nil, createErr
		}
		// Another user was faster.
		if link, err = qqLink(ctx, db, qq); err != nil || link == nil {
			return nil, errors.Join(createErr, err)
		}
	}
	if link.UserSocialPlatformInfo == userID {
		if link.Verified {
			return nil, nil
		}
		return nil, db.SocialPlatformInfo.UpdateOneID(link.ID).
			Where(socialplatforminfo.UserSocialPlatformInfoEQ(userID), socialplatforminfo.PlatformEQ(link.Platform), socialplatforminfo.PlatformUserIDEQ(qq)).
			SetVerified(true).Exec(ctx)
	}
	now := time.Now().UTC()
	taken, err := qqTaken(ctx, db, userID, link, now)
	if err != nil {
		return nil, err
	}
	// The lock of an account that got the number since the first look is not held.
	if !move || taken.code != codeQQBoundElsewhere || link.UserSocialPlatformInfo != previousOwner {
		return nil, taken
	}
	return moveQQ(ctx, apiHelper, link, userID, now)
}

// qqLink is who has the number, with their account, or nil.
func qqLink(ctx context.Context, db *postgresql.Client, qq string) (*postgresql.SocialPlatformInfo, error) {
	link, err := db.SocialPlatformInfo.Query().
		Where(socialplatforminfo.PlatformEQ(string(harukiAPIHelper.SocialPlatformQQ)), socialplatforminfo.PlatformUserIDEQ(qq)).
		WithUser(func(query *postgresql.UserQuery) {
			query.Select(userSchema.FieldEmail, userSchema.FieldRole, userSchema.FieldBanned)
		}).
		Only(ctx)
	if postgresql.IsNotFound(err) {
		return nil, nil
	}
	return link, err
}

func createQQLink(ctx context.Context, db *postgresql.Client, userID, qq string) error {
	if linked, err := hasSocialLink(ctx, db, userID); err != nil {
		return err
	} else if linked {
		return errQQReplacement
	}
	return db.SocialPlatformInfo.Create().
		SetPlatform(string(harukiAPIHelper.SocialPlatformQQ)).SetPlatformUserID(qq).SetVerified(true).SetUserID(userID).
		Exec(ctx)
}

func hasSocialLink(ctx context.Context, db *postgresql.Client, userID string) (bool, error) {
	return db.SocialPlatformInfo.Query().Where(socialplatforminfo.UserSocialPlatformInfoEQ(userID)).Exist(ctx)
}

// qqTaken says whether the number can move to the user. What needs an
// administrator comes first: nobody should unlink something in vain.
func qqTaken(ctx context.Context, db *postgresql.Client, userID string, link *postgresql.SocialPlatformInfo, now time.Time) (*qqTakenError, error) {
	owner := link.Edges.User
	switch {
	case owner == nil: // deleted between the two queries of qqLink
		return nil, errors.New("the account that has the QQ number is gone")
	case owner.Banned:
		return &qqTakenError{code: codeQQMoveNeedsAdmin, needsAdmin: "previous_owner_banned"}, nil
	case owner.Role != userSchema.RoleUser:
		return &qqTakenError{code: codeQQMoveNeedsAdmin, needsAdmin: "previous_owner_admin"}, nil
	case link.MovedAt != nil && now.Sub(*link.MovedAt) < qqMoveInterval:
		return &qqTakenError{code: codeQQMoveNeedsAdmin, needsAdmin: "moved_recently"}, nil
	}
	linked, err := hasSocialLink(ctx, db, userID)
	if err != nil {
		return nil, err
	}
	if linked {
		return &qqTakenError{code: codeQQUnlinkFirst}, nil
	}
	return &qqTakenError{code: codeQQBoundElsewhere}, nil
}

// moveQQ gives the number to the user and tells the previous owner. The caller
// holds the locks of both.
func moveQQ(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, link *postgresql.SocialPlatformInfo, userID string, now time.Time) (*movedQQ, error) {
	// The place in the queue comes first: a full queue must not keep a move from
	// its previous owner. What happens to the mail later does not undo the move.
	var notice *mailnotify.Reservation
	if apiHelper.SMTPClient != nil {
		if notice = mailnotify.Reserve(); notice == nil {
			return nil, errNoticeQueueFull
		}
		defer notice.Cancel()
	}
	grants, err := apiHelper.DBManager.DB.MoveSocialLink(ctx, link, userID, now)
	if err != nil {
		return nil, err
	}
	tellPreviousQQOwner(notice, apiHelper.SMTPClient, link, now)
	return &movedQQ{previousOwner: link.UserSocialPlatformInfo, deletedGrants: grants}, nil
}

func tellPreviousQQOwner(notice *mailnotify.Reservation, client *harukiSMTP.HarukiSMTPClient, link *postgresql.SocialPlatformInfo, at time.Time) {
	userID, address := link.UserSocialPlatformInfo, link.Edges.User.Email
	if notice == nil {
		harukiLogger.Warnf("No mail is configured to tell user %s that their QQ number moved", userID)
		return
	}
	message, err := mailtemplate.Render(mailtemplate.QQMoved(link.PlatformUserID, at))
	if err != nil {
		harukiLogger.Warnf("Failed to render the notice of a moved QQ number to user %s: %v", userID, err)
		return
	}
	notice.Send(func(context.Context) {
		if err := sendQQMovedMail(client, address, message); err != nil {
			harukiLogger.Warnf("Failed to send the notice of a moved QQ number to user %s: %v", userID, err)
		}
	})
}

// writeQQMovedAway is the entry of the previous owner, who can read it on their
// activity page. It says nothing about who has the number now; the request ID
// leads administrators to the entry that does.
func writeQQMovedAway(c fiber.Ctx, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, moved *movedQQ) {
	targetType, requestID := "user", harukiAPIHelper.RequestID(c)
	_ = harukiAPIHelper.WriteSystemLog(c.Context(), apiHelper, harukiAPIHelper.SystemLogEntry{
		ActorType:  harukiAPIHelper.SystemLogActorTypeSystem,
		Action:     "user.social_platform.qq.moved_away",
		TargetType: &targetType,
		TargetID:   &moved.previousOwner,
		Result:     harukiAPIHelper.SystemLogResultSuccess,
		RequestID:  &requestID,
		Metadata: map[string]any{
			"reason":        "moved_to_another_account",
			"deletedGrants": moved.deletedGrants,
		},
	})
}
