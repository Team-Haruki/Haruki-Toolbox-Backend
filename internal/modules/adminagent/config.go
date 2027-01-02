// Package adminagent lets a support agent (an AI program on the computer of an
// administrator) act for that administrator with a token. The administrator
// makes and revokes tokens under /api/admin/agent; the token opens nothing
// there. A token lasts a few days, holds only the permissions chosen for it, and
// stops as soon as its owner may no longer have one.
package adminagent

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// Config says who may have tokens. Its zero value is disabled: none of the
// routes are registered.
type Config struct {
	allowed map[string]struct{}
}

// Settings are the raw values of the section admin_agent.
type Settings struct {
	Enabled        bool
	AllowedUserIDs []string
}

// ParseConfig validates the section admin_agent. Somebody has to be named when
// it is enabled, and the list means nothing when it is not.
func ParseConfig(settings Settings) (Config, error) {
	if !settings.Enabled {
		return Config{}, nil
	}
	allowed := make(map[string]struct{}, len(settings.AllowedUserIDs))
	for i, id := range settings.AllowedUserIDs {
		id = strings.TrimSpace(id)
		if id == "" || strings.ContainsFunc(id, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			return Config{}, fmt.Errorf("admin_agent.allowed_user_ids: entry %d is not a user ID", i+1)
		}
		allowed[id] = struct{}{}
	}
	if len(allowed) == 0 {
		return Config{}, errors.New("admin_agent.allowed_user_ids must name somebody while admin_agent.enabled is true")
	}
	return Config{allowed: allowed}, nil
}

// Enabled reports whether anybody may have tokens.
func (c Config) Enabled() bool {
	return len(c.allowed) > 0
}

func (c Config) allows(userID string) bool {
	_, ok := c.allowed[userID]
	return ok
}
