package adminstats

import (
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"

	"github.com/gofiber/fiber/v3"
)

func handleGetDashboardStatistics(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		windowHours, err := parseStatisticsWindowHours(c.Query("hours"))
		if err != nil {
			return respondFiberOrBadRequest(c, err, "invalid hours")
		}

		stats, err := buildDashboardStatistics(c, apiHelper, windowHours)
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to query dashboard statistics")
		}

		return harukiAPIHelper.Responses.SuccessResponse(c, "success", stats)
	}
}

func handleGetStatisticsTimeseries(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		from, to, err := resolveUploadLogTimeRange(c.Query("from"), c.Query("to"), adminNow())
		if err != nil {
			return respondFiberOrBadRequest(c, err, "invalid time range")
		}

		bucket, err := parseStatisticsTimeseriesBucket(c.Query("bucket"))
		if err != nil {
			return respondFiberOrBadRequest(c, err, "invalid bucket")
		}

		tz, loc, err := parseStatisticsTimezone(c.Query("tz"))
		if err != nil {
			return respondFiberOrBadRequest(c, err, "invalid timezone")
		}

		resp, err := buildStatisticsTimeseries(c, apiHelper, from, to, bucket, tz, loc)
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to build statistics timeseries")
		}
		return harukiAPIHelper.Responses.SuccessResponse(c, "success", resp)
	}
}
