// Package idp keeps what the identity provider has to remember about logins and
// what neither Kratos nor Hydra tells: which sign-in answered which
// authorization request, when a second factor was really checked, which Hydra
// sessions came from which Kratos session, and whose session a logout ends.
//
// The state lives in a PostgreSQL database of its own (ent/idp). Nothing in it
// or in this package belongs to the toolbox, so that both can move to another
// service unchanged.
package idp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/idppg"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/idppg/hydrasession"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/idppg/loginrecord"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/idppg/logintransaction"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/idppg/logoutrequest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/idppg/predicate"

	"entgo.io/ent/dialect/sql/schema"
)

// ErrUnavailable wraps every failure of the database. A sign-in that cannot be
// looked up counts as none, so callers refuse instead of going on.
var ErrUnavailable = errors.New("identity state store unavailable")

const (
	// queryTimeout bounds one operation. The Kratos hook waits for one while the
	// user waits for the sign-in.
	queryTimeout = 3 * time.Second

	// TransactionTTL outlives a login challenge (Hydra ttl.login_consent_request,
	// 30 minutes by default). Hydra refuses the challenge of a forgotten
	// transaction, so it cannot be answered again. Logout requests are kept as
	// long.
	TransactionTTL = 2 * time.Hour
	// sessionTTL is how long sign-ins and session links are kept. It has to be
	// longer than a Kratos session lives.
	sessionTTL = 30 * 24 * time.Hour

	// sessionStartTolerance is how far the start of a Kratos session may be from
	// the sign-in that created it. Kratos takes both from one clock reading; only
	// the precision of the databases differs.
	sessionStartTolerance = time.Millisecond
)

// Assurance levels of one sign-in, as Kratos names them.
const (
	FirstFactor  = "aal1"
	SecondFactor = "aal2"
)

// Account is somebody signed in to Kratos. The zero value is nobody.
type Account struct {
	IdentityID string
	SessionID  string
}

// Transaction is one authorization request on its way through the login page.
type Transaction struct {
	ID          string // TransactionID of its login challenge
	BrowserHash string
	StartedAt   time.Time
	Original    Account // who was signed in at the start
	Answered    bool    // Hydra has its answer
	Failed      bool    // may still be rejected, but not accepted
}

// Login is one sign-in reported by Kratos.
type Login struct {
	TransactionID   string // empty: not for an authorization request
	IdentityID      string
	SessionID       string // empty: the sign-in creates the session
	Method          string
	AssuranceLevel  string
	AuthenticatedAt time.Time
}

// Session is the Kratos session a sign-in is looked up for.
type Session struct {
	Account
	IssuedAt time.Time // when the session began
}

// LogoutSession is the Kratos session of the browser that wants to sign out.
type LogoutSession struct {
	Account
	// Unnamed says that Kratos did not tell which session it was. Account is then
	// the likely one, if there is any.
	Unnamed bool
}

// TransactionID is the name of the transaction of a login challenge. The
// challenge itself, which answers the request, is never stored.
func TransactionID(challenge string) string { return Hash(challenge) }

// Hash is the form in which secrets are stored.
func Hash(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// Store reads and writes the state. Its database may be down or not migrated
// yet; every operation then fails with ErrUnavailable.
type Store struct {
	client      *idppg.Client
	autoMigrate bool
	migrated    atomic.Bool
}

// keepUnknownSchema has a migration leave alone what somebody added by hand. By
// default ent drops the CHECK constraints that it does not know.
var keepUnknownSchema = schema.WithSkipChanges(schema.DropColumn | schema.DropIndex | schema.DropCheck)

// NewStore returns a store on client. With autoMigrate, Migrate creates and
// updates the tables; otherwise somebody else has to, and Migrate only checks.
func NewStore(client *idppg.Client, autoMigrate bool) *Store {
	return &Store{client: client, autoMigrate: autoMigrate}
}

// Migrate brings the tables up to date, or fails when it may not and they
// cannot be read. After it succeeded once it does nothing.
func (s *Store) Migrate(ctx context.Context) error {
	if s.migrated.Load() {
		return nil
	}
	if s.autoMigrate {
		if err := s.client.Schema.Create(ctx, keepUnknownSchema); err != nil {
			return unavailable("migrate", err)
		}
	} else if err := s.readTables(ctx); err != nil {
		return unavailable("read the tables, which are not created automatically", err)
	}
	s.migrated.Store(true)
	return nil
}

// readTables fails when a table or one of its columns is missing.
func (s *Store) readTables(ctx context.Context) error {
	if _, err := s.client.LoginTransaction.Query().Limit(1).All(ctx); err != nil {
		return err
	}
	if _, err := s.client.LoginRecord.Query().Limit(1).All(ctx); err != nil {
		return err
	}
	if _, err := s.client.HydraSession.Query().Limit(1).All(ctx); err != nil {
		return err
	}
	_, err := s.client.LogoutRequest.Query().Limit(1).All(ctx)
	return err
}

// Begin stores a transaction unless its request has one already, and returns
// the stored one: the first look at a request decides.
func (s *Store) Begin(ctx context.Context, begin Transaction) (Transaction, error) {
	createCtx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	err := s.client.LoginTransaction.Create().
		SetID(begin.ID).
		SetBrowserHash(begin.BrowserHash).
		SetStartedAt(begin.StartedAt).
		SetOriginalIdentityID(begin.Original.IdentityID).
		SetOriginalSessionID(begin.Original.SessionID).
		Exec(createCtx)
	if err != nil && !idppg.IsConstraintError(err) {
		return Transaction{}, unavailable("begin login transaction", err)
	}
	stored, found, err := s.Transaction(ctx, begin.ID)
	if err == nil && !found {
		err = unavailable("begin login transaction", errors.New("the new row is gone"))
	}
	return stored, err
}

// Transaction returns the transaction with an ID, if there is one.
func (s *Store) Transaction(ctx context.Context, id string) (Transaction, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	row, err := s.client.LoginTransaction.Get(ctx, id)
	if idppg.IsNotFound(err) {
		return Transaction{}, false, nil
	}
	if err != nil {
		return Transaction{}, false, unavailable("read login transaction", err)
	}
	return Transaction{
		ID:          row.ID,
		BrowserHash: row.BrowserHash,
		StartedAt:   row.StartedAt,
		Original:    Account{IdentityID: row.OriginalIdentityID, SessionID: row.OriginalSessionID},
		Answered:    row.AnsweredAt != nil,
		Failed:      row.FailedAt != nil,
	}, true, nil
}

// Rebind gives a transaction to the browser with another cookie.
func (s *Store) Rebind(ctx context.Context, id, browserHash string) error {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	return unavailable("rebind login transaction",
		s.client.LoginTransaction.Update().Where(logintransaction.ID(id)).SetBrowserHash(browserHash).Exec(ctx))
}

// Answer marks a transaction as answered and tells whether this call did it.
// Of several concurrent calls exactly one does.
func (s *Store) Answer(ctx context.Context, id string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	changed, err := s.client.LoginTransaction.Update().
		Where(logintransaction.ID(id), logintransaction.AnsweredAtIsNil()).
		SetAnsweredAt(time.Now()).
		Save(ctx)
	if err != nil {
		return false, unavailable("answer login transaction", err)
	}
	return changed == 1, nil
}

// Reopen takes an Answer back that did not reach Hydra.
func (s *Store) Reopen(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	return unavailable("reopen login transaction",
		s.client.LoginTransaction.Update().Where(logintransaction.ID(id)).ClearAnsweredAt().Exec(ctx))
}

// Fail marks a transaction as one that must not be accepted any more. Hydra has
// no answer yet, so it can still be told that the login was rejected.
func (s *Store) Fail(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	return unavailable("fail login transaction",
		s.client.LoginTransaction.Update().Where(logintransaction.ID(id)).SetFailedAt(time.Now()).Exec(ctx))
}

// RecordLogin stores a sign-in.
func (s *Store) RecordLogin(ctx context.Context, login Login) error {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	return unavailable("record login", s.client.LoginRecord.Create().
		SetTransactionID(login.TransactionID).
		SetIdentityID(login.IdentityID).
		SetSessionID(login.SessionID).
		SetMethod(login.Method).
		SetAal(login.AssuranceLevel).
		SetAuthenticatedAt(login.AuthenticatedAt).
		Exec(ctx))
}

// SignedInFor tells whether the user of a session presented a first factor for
// a transaction, in that session or to begin it.
func (s *Store) SignedInFor(ctx context.Context, transactionID string, session Session) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	found, err := s.client.LoginRecord.Query().
		Where(loginrecord.TransactionID(transactionID), loginrecord.Aal(FirstFactor), loginOf(session)).
		Exist(ctx)
	return found, unavailable("look up login", err)
}

// Logins returns the sign-ins of a session, the one that began it included, the
// latest first.
func (s *Store) Logins(ctx context.Context, session Session) ([]Login, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	rows, err := s.client.LoginRecord.Query().
		Where(loginOf(session)).
		Order(idppg.Desc(loginrecord.FieldAuthenticatedAt)).
		All(ctx)
	if err != nil {
		return nil, unavailable("list logins", err)
	}
	logins := make([]Login, 0, len(rows))
	for _, row := range rows {
		logins = append(logins, Login{
			TransactionID:   row.TransactionID,
			IdentityID:      row.IdentityID,
			SessionID:       row.SessionID,
			Method:          row.Method,
			AssuranceLevel:  row.Aal,
			AuthenticatedAt: row.AuthenticatedAt,
		})
	}
	return logins, nil
}

// loginOf matches the sign-ins in a session and the one that began it.
func loginOf(session Session) predicate.LoginRecord {
	return loginrecord.And(
		loginrecord.IdentityID(session.IdentityID),
		loginrecord.Or(
			loginrecord.SessionID(session.SessionID),
			loginrecord.And(
				loginrecord.SessionID(""),
				loginrecord.AuthenticatedAtGTE(session.IssuedAt.Add(-sessionStartTolerance)),
				loginrecord.AuthenticatedAtLTE(session.IssuedAt.Add(sessionStartTolerance)),
			),
		),
	)
}

// SecondFactorAt returns when a second factor was last presented in a Kratos
// session, and the zero time when none was. A second factor that was only set
// up does not count: that is no sign-in.
func (s *Store) SecondFactorAt(ctx context.Context, sessionID string) (time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	row, err := s.client.LoginRecord.Query().
		Where(loginrecord.SessionID(sessionID), loginrecord.Aal(SecondFactor)).
		Order(idppg.Desc(loginrecord.FieldAuthenticatedAt)).
		First(ctx)
	if idppg.IsNotFound(err) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, unavailable("look up second factor", err)
	}
	return row.AuthenticatedAt, nil
}

// LinkHydraSession remembers which Kratos session a Hydra session came from.
func (s *Store) LinkHydraSession(ctx context.Context, sid string, account Account) error {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	return unavailable("link Hydra session", updateOrCreate(func() (int, error) {
		return s.client.HydraSession.Update().Where(hydrasession.ID(sid)).
			SetIdentityID(account.IdentityID).SetSessionID(account.SessionID).SetUpdatedAt(time.Now()).
			Save(ctx)
	}, func() error {
		return s.client.HydraSession.Create().SetID(sid).SetIdentityID(account.IdentityID).SetSessionID(account.SessionID).Exec(ctx)
	}))
}

// updateOrCreate writes a row that may exist or appear meanwhile.
func updateOrCreate(update func() (int, error), create func() error) error {
	changed, err := update()
	if err == nil && changed == 0 {
		if err = create(); idppg.IsConstraintError(err) {
			_, err = update()
		}
	}
	return err
}

// HydraSession returns whose Kratos session a Hydra session came from; the zero
// value when that is not known.
func (s *Store) HydraSession(ctx context.Context, sid string) (Account, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	row, err := s.client.HydraSession.Get(ctx, sid)
	if idppg.IsNotFound(err) {
		return Account{}, nil
	}
	if err != nil {
		return Account{}, unavailable("read Hydra session", err)
	}
	return Account{IdentityID: row.IdentityID, SessionID: row.SessionID}, nil
}

// HydraSessions returns the Hydra sessions that came from a Kratos session.
func (s *Store) HydraSessions(ctx context.Context, sessionID string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	sids, err := s.client.HydraSession.Query().Where(hydrasession.SessionID(sessionID)).IDs(ctx)
	return sids, unavailable("list Hydra sessions", err)
}

// HydraSessionsOfIdentity returns the Hydra sessions that came from any Kratos
// session of a user.
func (s *Store) HydraSessionsOfIdentity(ctx context.Context, identityID string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	sids, err := s.client.HydraSession.Query().Where(hydrasession.IdentityID(identityID)).IDs(ctx)
	return sids, unavailable("list Hydra sessions", err)
}

// MoveHydraSessions links the Hydra sessions of a Kratos session to the one that
// took its place.
func (s *Store) MoveHydraSessions(ctx context.Context, sessionID string, to Account) error {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	return unavailable("move Hydra sessions", s.client.HydraSession.Update().Where(hydrasession.SessionID(sessionID)).
		SetIdentityID(to.IdentityID).SetSessionID(to.SessionID).SetUpdatedAt(time.Now()).
		Exec(ctx))
}

// ForgetHydraSession removes the link of a Hydra session that was ended.
func (s *Store) ForgetHydraSession(ctx context.Context, sid string) error {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	_, err := s.client.HydraSession.Delete().Where(hydrasession.ID(sid)).Exec(ctx)
	return unavailable("forget Hydra session", err)
}

// RememberLogoutSession notes whose session the browser of a logout request has.
// The ID is the hash of the logout challenge.
func (s *Store) RememberLogoutSession(ctx context.Context, id string, session LogoutSession) error {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	return unavailable("remember logout session", updateOrCreate(func() (int, error) {
		return s.client.LogoutRequest.Update().Where(logoutrequest.ID(id)).
			SetIdentityID(session.IdentityID).SetSessionID(session.SessionID).SetUnnamed(session.Unnamed).SetUpdatedAt(time.Now()).
			Save(ctx)
	}, func() error {
		return s.client.LogoutRequest.Create().SetID(id).
			SetIdentityID(session.IdentityID).SetSessionID(session.SessionID).SetUnnamed(session.Unnamed).
			Exec(ctx)
	}))
}

// LogoutSession returns what RememberLogoutSession noted last; the zero value
// when nobody was signed in.
func (s *Store) LogoutSession(ctx context.Context, id string) (LogoutSession, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	row, err := s.client.LogoutRequest.Get(ctx, id)
	if idppg.IsNotFound(err) {
		return LogoutSession{}, nil
	}
	if err != nil {
		return LogoutSession{}, unavailable("read logout session", err)
	}
	return LogoutSession{Account: Account{IdentityID: row.IdentityID, SessionID: row.SessionID}, Unnamed: row.Unnamed}, nil
}

// Cleanup deletes what nothing asks for any more and returns the number of rows.
func (s *Store) Cleanup(ctx context.Context, now time.Time) (int, error) {
	transactions, err := s.client.LoginTransaction.Delete().Where(logintransaction.StartedAtLT(now.Add(-TransactionTTL))).Exec(ctx)
	if err != nil {
		return 0, unavailable("delete login transactions", err)
	}
	logouts, err := s.client.LogoutRequest.Delete().Where(logoutrequest.UpdatedAtLT(now.Add(-TransactionTTL))).Exec(ctx)
	if err != nil {
		return transactions, unavailable("delete logout requests", err)
	}
	logins, err := s.client.LoginRecord.Delete().Where(loginrecord.CreatedAtLT(now.Add(-sessionTTL))).Exec(ctx)
	if err != nil {
		return transactions + logouts, unavailable("delete login records", err)
	}
	sessions, err := s.client.HydraSession.Delete().Where(hydrasession.UpdatedAtLT(now.Add(-sessionTTL))).Exec(ctx)
	return transactions + logouts + logins + sessions, unavailable("delete Hydra sessions", err)
}

func unavailable(operation string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %s: %v", ErrUnavailable, operation, err)
}
