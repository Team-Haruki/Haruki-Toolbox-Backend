package upload

import (
	"context"
	"strconv"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
)

func (h *DataHandler) ProcessBirthdaySubscriptionAsync(userID int64, server utils.SupportedDataUploadServer, data map[string]any) {
	h.submitBackgroundTask("birthday-subscription", func() {
		h.processBirthdaySubscription(userID, server, data)
	})
}

func (h *DataHandler) processBirthdaySubscription(userID int64, server utils.SupportedDataUploadServer, data map[string]any) {
	redisManager := h.birthdayRedis()
	if redisManager == nil {
		h.Logger.Warnf("birthday subscription skipped: redis is unavailable server=%s uid=%d", server, userID)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), h.BirthdaySubscription.timeout())
	defer cancel()

	monitor, found, err := GetBirthdayMonitorMirror(ctx, redisManager, string(server), strconv.FormatInt(userID, 10))
	if err != nil {
		h.Logger.Warnf("birthday subscription monitor lookup failed: server=%s uid=%d err=%v", server, userID, err)
		return
	}
	if !found || monitor == nil || monitor.SubscriptionID == "" {
		h.Logger.Debugf("birthday subscription skipped: monitor not found server=%s uid=%d", server, userID)
		return
	}
	if monitor.ExpiresAt > 0 && (time.Now().Unix() >= monitor.ExpiresAt || birthdayMonitorTooLong(monitor.ExpiresAt)) {
		_ = DeleteBirthdayMonitorMirror(ctx, redisManager, monitor.SubscriptionID, monitor.SubscriptionVersion)
		h.Logger.Infof("birthday subscription expired and cleaned: server=%s uid=%d subscription=%s version=%s", server, userID, monitor.SubscriptionID, monitor.SubscriptionVersion)
		return
	}
	// A monitor belongs to the binding it was registered for. Without one it is
	// from an earlier release and soon runs out.
	if monitor.Binding != nil {
		binding, banned, err := birthdayMonitorBinding(ctx, h.DBManager, string(server), strconv.FormatInt(userID, 10))
		if err != nil {
			h.Logger.Warnf("birthday subscription skipped: game account lookup failed: server=%s uid=%d subscription=%s err=%v", server, userID, monitor.SubscriptionID, err)
			return
		}
		if banned || binding != *monitor.Binding {
			_ = DeleteBirthdayMonitorMirror(ctx, redisManager, monitor.SubscriptionID, monitor.SubscriptionVersion)
			h.Logger.Infof("birthday subscription removed, its game account binding has changed: server=%s uid=%d subscription=%s version=%s", server, userID, monitor.SubscriptionID, monitor.SubscriptionVersion)
			return
		}
	}

	h.Logger.Infof("birthday subscription monitor matched: server=%s uid=%d subscription=%s version=%s materials=%v notify_empty=%t", server, userID, monitor.SubscriptionID, monitor.SubscriptionVersion, monitor.MaterialIDs, monitor.NotifyEmpty)
	filtered, matchedMaterialIDs, emptyResult := FilterBirthdayPartyPayload(data, monitor.MaterialIDs)
	if emptyResult && !monitor.NotifyEmpty {
		h.Logger.Infof("birthday subscription update skipped: empty result server=%s uid=%d subscription=%s version=%s", server, userID, monitor.SubscriptionID, monitor.SubscriptionVersion)
		return
	}
	event, err := StoreBirthdayMonitorEvent(ctx, redisManager, monitor, BirthdayMonitorEvent{
		Region:             string(server),
		UID:                strconv.FormatInt(userID, 10),
		UploadTime:         int64FromAny(data["upload_time"]),
		MatchedMaterialIDs: matchedMaterialIDs,
		EmptyResult:        emptyResult,
		FilteredPayload:    filtered,
	})
	if err != nil {
		h.Logger.Warnf("birthday subscription event store failed: server=%s uid=%d subscription=%s err=%v", server, userID, monitor.SubscriptionID, err)
		return
	}
	h.Logger.Infof("birthday subscription event stored: event=%s subscription=%s version=%s empty_result=%t matched_material_ids=%v", event.EventID, event.SubscriptionID, event.SubscriptionVersion, event.EmptyResult, event.MatchedMaterialIDs)
	h.deliverBirthdayEvent(event)
}

func (h *DataHandler) birthdayRedis() *harukiRedis.HarukiRedisManager {
	if h == nil || h.DBManager == nil || h.DBManager.Redis == nil || h.DBManager.Redis.Redis == nil {
		return nil
	}
	return h.DBManager.Redis
}
