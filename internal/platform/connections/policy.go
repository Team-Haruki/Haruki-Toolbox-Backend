// Package connections decides what an identity at an app, such as a QQ number or
// the user of an official bot, may read of the game accounts in the Toolbox. It
// is the only place that does.
//
// A user connects an identity and chooses the game accounts and the kinds of
// data it may read. Before connections there were two other ways, which keep
// working until their rows have been moved: the user's own verified QQ account
// (social_platform_infos) and grants to an identity
// (authorize_social_platform_infos). They are for QQ only, see onlyConnected.
// Both open every account of the user, so:
//
//   - Where a user has a connection with an identity, it alone decides. The older
//     rows of the same identity are not looked at.
//   - Making a connection and ending one delete those rows in the same
//     transaction. An earlier version of the backend then refuses instead of
//     opening every account, and an ended connection does not revive them.
//   - A connection opens accounts that belong to its user now, never those that
//     somebody else shares with them.
//
// The Policy says for which users this is in use. For all others everything is
// as it was before connections.
package connections

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig"
)

// AppBot is the app of HarukiBot, the only one so far.
const AppBot = "haruki-bot"

const (
	PlatformQQ       = "qq"
	PlatformQQBot    = "qqbot"
	PlatformDiscord  = "discord"
	PlatformTelegram = "telegram"
)

// onlyConnected reports whether nothing but a connection gives an identity of
// platform access. The Toolbox had no bot there before connections, and anybody
// can look up the IDs of its users, so a row from before that names one counts
// for nothing.
func onlyConnected(platform string) bool {
	return platform == PlatformDiscord || platform == PlatformTelegram
}

// NeedsConsent reports whether a connection with an identity of platform exists
// only with the consent that data leaves China. Elsewhere that is a choice, see
// Choice.AbroadRender.
func NeedsConsent(platform string) bool { return onlyConnected(platform) }

// How a connection came about. It does not change what the identity may read.
const (
	SourceLinkCode = "link_code" // the identity sent a code from the user's page
	SourceQQMail   = "qq_mail"   // the user can read the mailbox of the QQ number
	SourceQQInput  = "qq_input"  // the user typed the QQ number
	SourceMigrated = "migrated"  // an earlier grant that the identity confirmed
	SourceLegacy   = "legacy"    // never stored: an earlier grant
)

const (
	ScopeAll      = "all"
	ScopeSelected = "selected"
)

const (
	DataSuite   = "suite"
	DataMySekai = "mysekai"
)

const (
	// MaxPerUser bounds the connections of a user.
	MaxPerUser = 50
	// MaxPerIdentity bounds the users an identity is connected with, without
	// those who only typed its number: anybody can do that to anybody.
	MaxPerIdentity = 100
	// MaxListed bounds the accounts that an identity can list.
	MaxListed = 100
)

// Identity is somebody at an app. The Toolbox compares it and reads nothing from
// it.
type Identity struct {
	Platform       string
	PlatformUserID string
}

// Policy says for whom connections are in use.
type Policy struct {
	settings runtimeconfig.Connections
	now      time.Time
}

func PolicyAt(settings runtimeconfig.Connections, now time.Time) Policy {
	return Policy{settings: settings, now: now}
}

// LoadPolicy reads the Policy. When the settings cannot be read now it uses the
// last ones, so that this does not stop what works without connections. It fails
// only if there are none: that must not count as off.
func LoadPolicy(ctx context.Context, source interface {
	CurrentRuntimeConfig(context.Context) (runtimeconfig.Snapshot, error)
}) (Policy, error) {
	snapshot, err := source.CurrentRuntimeConfig(ctx)
	if errors.Is(err, runtimeconfig.ErrNeverLoaded) {
		return Policy{}, err
	}
	return PolicyAt(snapshot.ConnectionSettings(), time.Now()), nil
}

// EnabledFor reports whether userID uses connections.
func (p Policy) EnabledFor(userID string) bool {
	switch p.settings.Mode {
	case runtimeconfig.ConnectionsOn:
		return true
	case runtimeconfig.ConnectionsTrial:
		return slices.Contains(p.settings.TrialUserIDs, userID)
	default:
		return false
	}
}

// Off reports whether nobody uses connections.
func (p Policy) Off() bool {
	return p.settings.Mode != runtimeconfig.ConnectionsOn &&
		(p.settings.Mode != runtimeconfig.ConnectionsTrial || len(p.settings.TrialUserIDs) == 0)
}

// LegacyEnd is when grants stop working that the identity has not confirmed; nil
// means that no date is set.
func (p Policy) LegacyEnd() *time.Time { return p.settings.LegacyGrantsEndAt }

func (p Policy) legacyEnded() bool {
	return p.settings.LegacyGrantsEndAt != nil && !p.now.Before(*p.settings.LegacyGrantsEndAt)
}

// needsConfirmation reports whether the identity has to confirm grants from
// before connections. A QQ number does not: it is connected by typing it, which
// is what its grants were made with.
func needsConfirmation(identity Identity) bool { return identity.Platform != PlatformQQ }
