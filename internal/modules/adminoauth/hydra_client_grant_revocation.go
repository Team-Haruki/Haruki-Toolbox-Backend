package adminoauth

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	oauth2Module "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/oauth2"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

// hydraClientRevocationTimeout is the total time a change of the active flag or a
// revoke may take, because it holds the exclusive grant lock of the client all along.
// It leaves room below the 60 s after which the web frontend gives up and never sees
// the outcome.
var hydraClientRevocationTimeout = 30 * time.Second

// withHydraRevocationStep limits one step that may go unanswered, so that it leaves
// time for the steps after it.
func withHydraRevocationStep(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, hydraClientRevocationTimeout/3)
}

// hydraUserScanStart picks the user at which a scan of n local users starts.
var hydraUserScanStart = rand.IntN

// hydraClientGrantRevocation is the outcome of revoking one client's grants subject
// by subject.
type hydraClientGrantRevocation struct {
	// records are the client's consent sessions held by local users, when asked for.
	records    []hydraClientAuthorizationRecord
	recordsErr error
	// holdersOnly is set when the grant store named the subjects, so that each of them
	// held a grant. The scan of all local users includes subjects that held nothing.
	holdersOnly bool
	// revoked counts the subjects whose revocation Hydra accepted.
	revoked int
	// failed lists the subjects without a confirmed revocation: Hydra refused, did
	// not answer, or time ran out before their turn.
	failed []string
	// users are the local users the revocation covered.
	users []*postgresql.User
}

// Hydra v25.4.0 requires a subject for consent revocation by client. The grant store
// names the subjects that hold grants. Without it, or when it cannot be read, both
// subjects of every local user are tried, tens of thousands of requests on a large
// installation; subjects with no local user are then outside this sweep. That scan
// starts at a random user each time: when it cannot finish in time, the next attempt
// must not end at the same users again. The consent list never decides whom to revoke,
// because it omits some grants whose refresh tokens are still valid; the holders it
// names only go first in the scan.
//
// A local user lookup failure prevents the sweep. withRecords also collects the
// consent sessions for the counts; that is best effort, and a failed listing does not
// prevent the revocations. The scan of a large installation goes without: listing takes
// as many requests as the scan itself, which needs all the time there is.
func revokeHydraClientGrantsPerSubject(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, hydraConfig *harukiOAuth2.HydraConfig, clientID string, withRecords bool) (hydraClientGrantRevocation, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		// An empty client ID would revoke every client of each subject.
		return hydraClientGrantRevocation{}, errors.New("client id is required")
	}
	users, err := loadHydraAuthorizationUsers(ctx, apiHelper.DBManager.DB)
	if err != nil {
		return hydraClientGrantRevocation{}, err
	}
	lookupCtx, cancelLookup := withHydraRevocationStep(ctx)
	subjects, err := hydraConfig.ListGrantSubjects(lookupCtx, clientID)
	cancelLookup()
	holdersOnly := err == nil
	if holdersOnly {
		users = hydraUsersWithSubjects(users, subjects)
	} else {
		if !errors.Is(err, harukiOAuth2.ErrGrantStoreNotConfigured) {
			harukiLogger.Warnf("Failed to list grant subjects of oauth client %s, trying every local user: %v", clientID, err)
		}
		if len(users) > 0 {
			start := hydraUserScanStart(len(users))
			users = slices.Concat(users[start:], users[:start])
		}
	}
	result := hydraClientGrantRevocation{users: users, holdersOnly: holdersOnly}
	switch {
	case !withRecords:
	case !holdersOnly && len(users) > maxAuthorizationScanSubjects:
		result.recordsErr = errAuthorizationScanLimited
	default:
		countCtx, cancelCount := withHydraRevocationStep(ctx)
		result.records, result.recordsErr = collectHydraClientAuthorizationRecordsForUsers(countCtx, hydraConfig, clientID, users, 0)
		cancelCount()
	}
	if !holdersOnly {
		// Holders appear twice in this list; their subjects are kept once.
		holdersFirst := make([]*postgresql.User, 0, len(result.records)+len(users))
		for _, record := range result.records {
			holdersFirst = append(holdersFirst, record.User)
		}
		subjects = hydraClientAuthorizationSubjects(append(holdersFirst, users...))
	}
	result.revoked, result.failed, err = oauth2Module.RevokeHydraClientConsentSessions(ctx, hydraConfig, clientID, subjects)
	if err != nil {
		harukiLogger.Warnf("Failed to revoke hydra consent sessions of oauth client %s: %v", clientID, err)
	}
	return result, nil
}

// hydraUsersWithSubjects keeps the users that one of the subjects belongs to.
func hydraUsersWithSubjects(users []*postgresql.User, subjects []string) []*postgresql.User {
	wanted := make(map[string]struct{}, len(subjects))
	for _, subject := range subjects {
		wanted[subject] = struct{}{}
	}
	return slices.DeleteFunc(users, func(user *postgresql.User) bool {
		return !slices.ContainsFunc(oauth2Module.HydraSubjectsForUser(user.ID, user.KratosIdentityID), func(subject string) bool {
			_, ok := wanted[subject]
			return ok
		})
	})
}

func hydraClientAuthorizationSubjects(users []*postgresql.User) []string {
	subjects := make([]string, 0, len(users))
	seen := make(map[string]struct{}, len(users))
	for _, user := range users {
		for _, subject := range oauth2Module.HydraSubjectsForUser(user.ID, user.KratosIdentityID) {
			if _, ok := seen[subject]; ok {
				continue
			}
			seen[subject] = struct{}{}
			subjects = append(subjects, subject)
		}
	}
	return subjects
}

func (r hydraClientGrantRevocation) complete() bool {
	return len(r.failed) == 0
}

// nothingRevoked tells a failure from a partial success: some subjects failed and no
// grant is confirmed revoked. The scan of all local users also counts subjects that
// held nothing, such as a holder's empty second subject, so there the listed grants
// decide as well. Subjects from the grant store all held one, listed or not.
func (r hydraClientGrantRevocation) nothingRevoked() bool {
	if r.complete() {
		return false
	}
	return r.revoked == 0 || !r.holdersOnly && len(r.records) > 0 && r.revokedAuthorizations() == 0
}

// revokedAuthorizations counts the grants confirmed revoked: the records whose user
// had no failed subject. A record does not say which of its user's subjects holds
// the session, so a grant is not counted while any subject of its user failed.
func (r hydraClientGrantRevocation) revokedAuthorizations() int {
	failed := make(map[string]struct{}, len(r.failed))
	for _, subject := range r.failed {
		failed[subject] = struct{}{}
	}
	subjectFailed := func(subject string) bool {
		_, ok := failed[subject]
		return ok
	}
	count := 0
	for _, record := range r.records {
		if record.User == nil {
			continue
		}
		if !slices.ContainsFunc(oauth2Module.HydraSubjectsForUser(record.User.ID, record.User.KratosIdentityID), subjectFailed) {
			count++
		}
	}
	return count
}

// failedSubjectsVisibleTo lists, sorted, the failed subjects of the actor and of the
// users the actor may manage, and for a super admin also those without a local user;
// complete() still reports the others. Today only super admins reach the routes that
// call it (RequireSuperAdmin), and they may manage everyone, so nothing is filtered
// in production. The filter is defense in depth: admin reads about a target user must
// pass EnsureAdminCanManageTargetUser, so a plain admin must not see a super admin's
// subjects if the guard is ever relaxed. The result is never nil, so it encodes as []
// rather than null.
func (r hydraClientGrantRevocation) failedSubjectsVisibleTo(actorUserID, actorRole string) []string {
	visible := make([]string, 0, len(r.failed))
	if len(r.failed) == 0 {
		return visible
	}
	owners := make(map[string]*postgresql.User)
	users := r.users
	if len(users) == 0 {
		for _, record := range r.records {
			if record.User != nil {
				users = append(users, record.User)
			}
		}
	}
	for _, user := range users {
		for _, subject := range oauth2Module.HydraSubjectsForUser(user.ID, user.KratosIdentityID) {
			owners[subject] = user
		}
	}
	for _, subject := range r.failed {
		owner := owners[subject]
		if owner == nil {
			if adminCoreModule.NormalizeRole(actorRole) == adminCoreModule.RoleSuperAdmin {
				visible = append(visible, subject)
			}
			continue
		}
		if owner.ID == actorUserID || adminCoreModule.EnsureAdminCanManageTargetUser(actorUserID, actorRole, owner.ID, string(owner.Role)) == nil {
			visible = append(visible, subject)
		}
	}
	slices.Sort(visible)
	return visible
}
