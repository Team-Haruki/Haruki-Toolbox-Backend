package usersocial

import (
	"crypto/subtle"
	"errors"
	"net/url"
	"regexp"
	"strings"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
)

// BotVerifyConfigOptions contains the startup secret used by the social
// platform bot verification endpoint.
type BotVerifyConfigOptions struct {
	Token string
}

// BotVerifyConfig is an immutable, per-application view of the bot
// verification secret. Keeping the field private prevents handlers from
// reaching back into mutable process-wide configuration.
type BotVerifyConfig struct {
	token string
}

func NewBotVerifyConfig(options BotVerifyConfigOptions) BotVerifyConfig {
	if config.IsExampleCredential(options.Token) {
		return BotVerifyConfig{}
	}
	return BotVerifyConfig{token: options.Token}
}

// BotLinks lead people to our bots at other apps. The page offers an app only if
// it has a link.
type BotLinks struct{ discord, telegram string }

var telegramUsername = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{4,31}$`)

// NewBotLinks takes the user name of the bot at Telegram, without the @, and the
// address at discord.com with which people add the bot there. Either can be
// empty.
func NewBotLinks(telegramBot, discordURL string) (BotLinks, error) {
	var links BotLinks
	if telegramBot != "" {
		if !telegramUsername.MatchString(telegramBot) {
			return BotLinks{}, errors.New("haruki_bot.telegram_username must be a user name without the @")
		}
		links.telegram = "https://t.me/" + telegramBot
	}
	if discordURL != "" {
		u, err := url.Parse(discordURL)
		if err != nil || u.Scheme != "https" || u.Host != "discord.com" || u.User != nil {
			return BotLinks{}, errors.New("haruki_bot.discord_url must begin with https://discord.com/")
		}
		links.discord = u.String()
	}
	return links, nil
}

// telegramStart is the link that sends code to the bot once the user has pressed
// the button of Telegram, or "".
func (l BotLinks) telegramStart(code string) string {
	if l.telegram == "" {
		return ""
	}
	return l.telegram + "?start=" + url.QueryEscape(code)
}

func (c BotVerifyConfig) authorizes(token string) bool {
	return strings.TrimSpace(c.token) != "" && subtle.ConstantTimeCompare([]byte(token), []byte(c.token)) == 1
}
