package admincontent

import (
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/friendlink"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/grouplist"

	sql "entgo.io/ent/dialect/sql"
	"github.com/gofiber/fiber/v3"
)

func parseAdminPathPositiveInt(raw string, name string) (int, error) {
	value64, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || value64 <= 0 {
		return 0, fiber.NewError(fiber.StatusBadRequest, name+" must be a positive integer")
	}
	return int(value64), nil
}

func sanitizeAdminTags(values []string) []string {
	if len(values) == 0 {
		return nil
	}

	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, v := range values {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func parseAdminFriendLinkPayload(c fiber.Ctx) (*adminFriendLinkPayload, error) {
	if encoding := c.Get(fiber.HeaderContentEncoding); encoding != "" && !strings.EqualFold(encoding, "identity") {
		return nil, fiber.NewError(fiber.StatusUnsupportedMediaType, "compressed friend link bodies are not supported")
	}
	if len(c.Request().Body()) > FriendLinkBodyLimit {
		return nil, fiber.NewError(fiber.StatusRequestEntityTooLarge, "friend link body is too large")
	}
	var payload adminFriendLinkPayload
	if err := c.Bind().Body(&payload); err != nil {
		return nil, fiber.NewError(fiber.StatusBadRequest, "invalid request payload")
	}

	payload.Name = strings.TrimSpace(payload.Name)
	payload.Description = strings.TrimSpace(payload.Description)
	payload.Avatar = strings.TrimSpace(payload.Avatar)
	payload.URL = strings.TrimSpace(payload.URL)
	if len(payload.Tags) > postgresql.MaxFriendLinkTags {
		return nil, fiber.NewError(fiber.StatusBadRequest, "too many friend link tags")
	}
	payload.Tags = sanitizeAdminTags(payload.Tags)
	if err := postgresql.ValidateFriendLinkTags(payload.Tags); err != nil {
		return nil, fiber.NewError(fiber.StatusBadRequest, err.Error())
	}
	if payload.SortOrder == 0 {
		payload.SortOrder = payload.SortOrderSnake
	}
	if payload.SortOrder < 0 {
		payload.SortOrder = 0
	}

	if payload.Name == "" {
		return nil, fiber.NewError(fiber.StatusBadRequest, "name is required")
	}
	if payload.Description == "" {
		return nil, fiber.NewError(fiber.StatusBadRequest, "description is required")
	}
	if payload.URL == "" {
		return nil, fiber.NewError(fiber.StatusBadRequest, "url is required")
	}
	if utf8.RuneCountInString(payload.Name) > 100 {
		return nil, fiber.NewError(fiber.StatusBadRequest, "name exceeds max length")
	}
	if utf8.RuneCountInString(payload.Description) > 300 {
		return nil, fiber.NewError(fiber.StatusBadRequest, "description exceeds max length")
	}
	if utf8.RuneCountInString(payload.Avatar) > 500 {
		return nil, fiber.NewError(fiber.StatusBadRequest, "avatar exceeds max length")
	}
	if utf8.RuneCountInString(payload.URL) > 500 {
		return nil, fiber.NewError(fiber.StatusBadRequest, "url exceeds max length")
	}
	return &payload, nil
}

func parseAdminFriendGroupPayload(c fiber.Ctx) (*adminFriendGroupPayload, error) {
	var payload adminFriendGroupPayload
	if err := c.Bind().Body(&payload); err != nil {
		return nil, fiber.NewError(fiber.StatusBadRequest, "invalid request payload")
	}

	groupName := strings.TrimSpace(payload.Group)
	if groupName == "" {
		groupName = strings.TrimSpace(payload.GroupName)
	}
	if groupName == "" {
		groupName = strings.TrimSpace(payload.GroupNameSnake)
	}
	if groupName == "" {
		groupName = strings.TrimSpace(payload.Name)
	}

	payload.Group = groupName
	if payload.Group == "" {
		return nil, fiber.NewError(fiber.StatusBadRequest, "group is required")
	}
	if utf8.RuneCountInString(payload.Group) > 64 {
		return nil, fiber.NewError(fiber.StatusBadRequest, "group exceeds max length")
	}
	if payload.SortOrder == 0 {
		payload.SortOrder = payload.SortOrderSnake
	}
	if payload.SortOrder < 0 {
		payload.SortOrder = 0
	}
	return &payload, nil
}

func normalizeAdminOptionalString(raw *string, maxLen int, fieldName string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(*raw)
	if utf8.RuneCountInString(trimmed) > maxLen {
		return nil, fiber.NewError(fiber.StatusBadRequest, fieldName+" exceeds max length")
	}
	out := trimmed
	return &out, nil
}

func isWebsiteURL(raw string) bool {
	parsed, err := url.Parse(raw)
	return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Hostname() != ""
}

func parseAdminFriendGroupItemPayload(c fiber.Ctx) (*adminFriendGroupItemPayload, error) {
	var payload adminFriendGroupItemPayload
	if err := c.Bind().Body(&payload); err != nil {
		return nil, fiber.NewError(fiber.StatusBadRequest, "invalid request payload")
	}

	payload.Name = strings.TrimSpace(payload.Name)
	groupInfo := strings.TrimSpace(payload.GroupInfo)
	if groupInfo == "" {
		groupInfo = strings.TrimSpace(payload.GroupInfoSnake)
	}
	detail := strings.TrimSpace(payload.Detail)
	if detail == "" {
		detail = strings.TrimSpace(payload.Description)
	}
	payload.GroupInfo = groupInfo
	payload.Detail = detail
	var err error
	payload.Avatar, err = normalizeAdminOptionalString(payload.Avatar, 500, "avatar")
	if err != nil {
		return nil, err
	}
	payload.Bg, err = normalizeAdminOptionalString(payload.Bg, 500, "bg")
	if err != nil {
		return nil, err
	}
	payload.URL, err = normalizeAdminOptionalString(payload.URL, 500, "url")
	if err != nil {
		return nil, err
	}
	if payload.URL != nil && *payload.URL != "" && !isWebsiteURL(*payload.URL) {
		return nil, fiber.NewError(fiber.StatusBadRequest, "url must be an http or https address")
	}

	if payload.Name == "" {
		return nil, fiber.NewError(fiber.StatusBadRequest, "name is required")
	}
	if payload.GroupInfo == "" {
		return nil, fiber.NewError(fiber.StatusBadRequest, "groupInfo is required")
	}
	if payload.Detail == "" {
		return nil, fiber.NewError(fiber.StatusBadRequest, "detail is required")
	}
	if utf8.RuneCountInString(payload.Name) > 64 {
		return nil, fiber.NewError(fiber.StatusBadRequest, "name exceeds max length")
	}
	if utf8.RuneCountInString(payload.GroupInfo) > 100 {
		return nil, fiber.NewError(fiber.StatusBadRequest, "groupInfo exceeds max length")
	}
	if utf8.RuneCountInString(payload.Detail) > 300 {
		return nil, fiber.NewError(fiber.StatusBadRequest, "detail exceeds max length")
	}
	if payload.SortOrder == 0 {
		payload.SortOrder = payload.SortOrderSnake
	}
	if payload.SortOrder < 0 {
		payload.SortOrder = 0
	}
	return &payload, nil
}

func buildAdminFriendLinkItem(row *postgresql.FriendLink) adminFriendLinkItem {
	return adminFriendLinkItem{
		ID:          row.ID,
		Name:        row.Name,
		Description: row.Description,
		Avatar:      row.Avatar,
		URL:         row.URL,
		Tags:        append([]string(nil), row.Tags...),
		SortOrder:   row.SortOrder,
	}
}

func buildAdminFriendLinkCreateBuilder(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, payload *adminFriendLinkPayload) *postgresql.FriendLinkCreate {
	return apiHelper.DBManager.DB.FriendLink.Create().
		SetName(payload.Name).
		SetDescription(payload.Description).
		SetAvatar(payload.Avatar).
		SetURL(payload.URL).
		SetTags(payload.Tags).
		SetSortOrder(payload.SortOrder)
}

func queryNextFriendLinkID(c fiber.Ctx, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) (int, error) {
	row, err := apiHelper.DBManager.DB.FriendLink.Query().
		Order(friendlink.ByID(sql.OrderDesc())).
		Select(friendlink.FieldID).
		First(c.Context())
	if err != nil {
		if postgresql.IsNotFound(err) {
			return 1, nil
		}
		return 0, err
	}
	return row.ID + 1, nil
}

func buildAdminFriendGroupItems(rows []*postgresql.GroupList) []adminFriendGroupItem {
	items := make([]adminFriendGroupItem, 0, len(rows))
	for _, row := range rows {
		item := adminFriendGroupItem{
			ID:        row.ID,
			Name:      row.Name,
			GroupInfo: row.GroupInfo,
			Detail:    row.Detail,
			URL:       row.URL,
			SortOrder: row.SortOrder,
		}
		if row.Avatar != nil {
			avatar := *row.Avatar
			item.Avatar = &avatar
		}
		if row.Bg != nil {
			bg := *row.Bg
			item.Bg = &bg
		}
		items = append(items, item)
	}
	return items
}

func buildAdminFriendGroupItemCreateBuilder(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, groupID int, payload *adminFriendGroupItemPayload) *postgresql.GroupListCreate {
	builder := apiHelper.DBManager.DB.GroupList.Create().
		SetGroupID(groupID).
		SetName(payload.Name).
		SetGroupInfo(payload.GroupInfo).
		SetDetail(payload.Detail).
		SetSortOrder(payload.SortOrder)
	if payload.Avatar != nil && *payload.Avatar != "" {
		builder.SetAvatar(*payload.Avatar)
	}
	if payload.Bg != nil && *payload.Bg != "" {
		builder.SetBg(*payload.Bg)
	}
	if payload.URL != nil && *payload.URL != "" {
		builder.SetURL(*payload.URL)
	}
	return builder
}

func queryNextFriendGroupItemID(c fiber.Ctx, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) (int, error) {
	row, err := apiHelper.DBManager.DB.GroupList.Query().
		Order(grouplist.ByID(sql.OrderDesc())).
		Select(grouplist.FieldID).
		First(c.Context())
	if err != nil {
		if postgresql.IsNotFound(err) {
			return 1, nil
		}
		return 0, err
	}
	return row.ID + 1, nil
}
