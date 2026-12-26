package harukibotneo

import (
	"context"
	"strconv"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/neopg/user"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/socialplatforminfo"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	goredis "github.com/redis/go-redis/v9"
)

// A bot belongs to a QQ number, not to an account of the Toolbox. Whoever has
// entered the code from the mailbox of that number may manage its bot for a while.
const ownerProofTTL = 30 * time.Minute

// rememberProof notes that userID can read the mailbox of qq.
func rememberProof(ctx context.Context, redis *harukiRedis.HarukiRedisManager, userID, qq string, now time.Time) error {
	key := redis.KeyBuilder().BuildBotOwnerProofKey(userID)
	pipe := redis.Redis.TxPipeline()
	pipe.ZAdd(ctx, key, goredis.Z{Score: float64(now.Add(ownerProofTTL).UnixMilli()), Member: qq})
	pipe.PExpire(ctx, key, ownerProofTTL)
	_, err := pipe.Exec(ctx)
	return err
}

// ownBots returns the bots of the numbers that userID has proven, with the
// number of each: by a code entered here lately, or as the QQ of the account.
func ownBots(ctx context.Context, db *database.HarukiToolboxDBManager, userID string, now time.Time) (map[int]int64, error) {
	proven, err := db.Redis.Redis.ZRangeArgs(ctx, goredis.ZRangeArgs{
		Key: db.Redis.KeyBuilder().BuildBotOwnerProofKey(userID), ByScore: true, Start: "(" + strconv.FormatInt(now.UnixMilli(), 10), Stop: "+inf",
	}).Result()
	if err != nil {
		return nil, err
	}
	linked, err := db.DB.SocialPlatformInfo.Query().
		Where(socialplatforminfo.UserSocialPlatformInfoEQ(userID), socialplatforminfo.PlatformEQ("qq"), socialplatforminfo.VerifiedEQ(true)).
		Select(socialplatforminfo.FieldPlatformUserID).Strings(ctx)
	if err != nil {
		return nil, err
	}
	var numbers []int64
	for _, qq := range append(proven, linked...) {
		if number, err := strconv.ParseInt(qq, 10, 64); err == nil && number > 0 {
			numbers = append(numbers, number)
		}
	}
	if len(numbers) == 0 {
		return nil, nil
	}
	rows, err := db.BotDB.User.Query().Where(user.OwnerUserIDIn(numbers...)).Select(user.FieldBotID, user.FieldOwnerUserID).All(ctx)
	if err != nil {
		return nil, err
	}
	bots := make(map[int]int64, len(rows))
	for _, row := range rows {
		bots[row.BotID] = row.OwnerUserID
	}
	return bots, nil
}
