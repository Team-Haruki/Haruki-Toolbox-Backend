// Package tickettriage takes a first look at new tickets: a language model names
// the topic of a ticket and what could be done about it, rules of the backend
// check that, and the result is recorded for the administrators. Nothing here
// changes, answers or closes a ticket.
package tickettriage

import (
	"context"
	"errors"
	"sync"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig"
	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/predicate"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticket"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticketmessage"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/tickettriage"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/redact"
)

const (
	// Creating a ticket waits at most this long for the mode, and for the row that
	// it writes. Both take milliseconds.
	modeTimeout   = 200 * time.Millisecond
	recordTimeout = 500 * time.Millisecond

	// maxAge is when a judgement would come too late to be of use.
	maxAge = 5 * time.Minute
	// sweepInterval finds rows whose worker is gone, and those of other instances.
	sweepInterval = 30 * time.Second
	sweepBatch    = 100
	// finishTimeout is for writing a result, which also has to work when the time
	// for the ticket is over or the process is stopping.
	finishTimeout = 3 * time.Second
	// claimMargin is what a claim lasts longer than the time for one ticket.
	claimMargin = 2 * finishTimeout

	limitWindow = 24 * time.Hour

	duplicateWindow     = 7 * 24 * time.Hour
	duplicateCandidates = 10
)

// Why a ticket was not judged, besides what the model client and parseAnswer
// report.
const (
	failDailyLimit      failure = "daily_limit"
	failUserDailyLimit  failure = "user_daily_limit"
	failLimitsUnchecked failure = "limits_unavailable"
	failExpired         failure = "expired"
	failInternal        failure = "internal_error"
)

// Service records which tickets are to be judged, and judges them one after the
// other. The rows in ticket_triages are the queue: it has no limit that could
// refuse a ticket, and it outlives the process.
type Service struct {
	cfg      Config
	db       *postgresql.Client
	redis    *harukiRedis.HarukiRedisManager
	settings *runtimeconfig.Service
	model    *model
	logger   *harukiLogger.Logger

	wake chan struct{}
	now  func() time.Time
	// failing keeps a database that stays away from being logged at every sweep.
	failing bool
}

// New returns nil when cfg is switched off. Rows that are still pending then stay
// as they are until it is switched on again.
func New(cfg Config, db *postgresql.Client, redis *harukiRedis.HarukiRedisManager, settings *runtimeconfig.Service, logger *harukiLogger.Logger) *Service {
	if !cfg.Enabled() {
		return nil
	}
	return &Service{
		cfg: cfg, db: db, redis: redis, settings: settings, model: newModel(cfg), logger: logger,
		wake: make(chan struct{}, 1), now: time.Now,
	}
}

// Wanted reports whether new tickets are judged at the moment. A mode that cannot
// be read is off.
func (s *Service) Wanted(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, modeTimeout)
	defer cancel()
	return s.switchedOn(ctx)
}

func (s *Service) switchedOn(ctx context.Context) bool {
	snapshot, err := s.settings.Current(ctx)
	return err == nil && snapshot.TicketTriage() != runtimeconfig.TicketTriageOff
}

// Record notes in the transaction that creates the ticket that it is to be
// judged. When that fails, the transaction goes on without the note.
func (s *Service) Record(ctx context.Context, tx *postgresql.Tx, ticketID int) {
	err := tx.Attempt(ctx, recordTimeout, func() error {
		return harukiBackground.GuardErr("record of a ticket to judge", func() error {
			return tx.TicketTriage.Create().SetTicketID(ticketID).SetCreatedAt(s.now()).
				// The mode "auto" does nothing more yet, and the row says what was done.
				SetMode(tickettriage.ModeObserve).
				Exec(ctx)
		})
	})
	if err != nil {
		s.logger.Warnf("a new ticket will not be judged: %s", redact.Cause(err))
	}
}

// Wake has the worker look for recorded tickets now. It never waits.
func (s *Service) Wake() {
	select {
	case s.wake <- struct{}{}:
	default: // it will look anyway
	}
}

// Start judges recorded tickets until ctx ends, beginning with those that an
// earlier process left. The returned function waits for the worker to stop.
// Several instances may run one each.
func (s *Service) Start(ctx context.Context) (wait func()) {
	var wg sync.WaitGroup
	wg.Go(func() {
		ticker := time.NewTicker(sweepInterval)
		defer ticker.Stop()
		for {
			harukiBackground.Guard("ticket triage", func() { s.sweep(ctx) })
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			case <-s.wake:
			}
		}
	})
	return wg.Wait
}

// sweep gives up the rows that are too old and judges the others.
func (s *Service) sweep(ctx context.Context) {
	err := s.expire(ctx)
	for err == nil && ctx.Err() == nil && s.switchedOn(ctx) {
		var row *postgresql.TicketTriage
		if row, err = s.claim(ctx); err != nil || row == nil {
			break
		}
		s.handle(ctx, row)
	}
	if ctx.Err() != nil {
		return
	}
	if err != nil && !s.failing {
		s.logger.Warnf("ticket triage cannot read its rows, trying again: %s", redact.Cause(err))
	}
	s.failing = err != nil
}

// unclaimed selects the pending rows that no worker has. A claim ends by itself,
// for a worker that is gone cannot give it back.
func (s *Service) unclaimed() predicate.TicketTriage {
	return tickettriage.And(
		tickettriage.StateEQ(tickettriage.StatePending),
		tickettriage.Or(tickettriage.ClaimedAtIsNil(), tickettriage.ClaimedAtLT(s.now().Add(-s.cfg.timeout-claimMargin))),
	)
}

func (s *Service) expire(ctx context.Context) error {
	rows, err := s.db.TicketTriage.Query().
		Where(s.unclaimed(), tickettriage.CreatedAtLT(s.now().Add(-maxAge))).
		Order(tickettriage.ByID()).Limit(sweepBatch).WithTicket().All(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		s.finish(ctx, row, result{err: failExpired})
	}
	return nil
}

// claim takes the oldest row that nobody has; nil means that there is none. When
// several workers want the same row, attempts has changed for all but one.
func (s *Service) claim(ctx context.Context) (*postgresql.TicketTriage, error) {
	for {
		row, err := s.db.TicketTriage.Query().
			Where(s.unclaimed(), tickettriage.CreatedAtGTE(s.now().Add(-maxAge))).
			Order(tickettriage.ByID()).WithTicket().First(ctx)
		if postgresql.IsNotFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		taken, err := s.owned(row).SetClaimedAt(s.now()).AddAttempts(1).Save(ctx)
		if err != nil {
			return nil, err
		}
		if taken == 1 {
			row.Attempts++
			return row, nil
		}
	}
}

// owned updates the row if nobody else has taken or finished it since it was read.
func (s *Service) owned(row *postgresql.TicketTriage) *postgresql.TicketTriageUpdate {
	return s.db.TicketTriage.Update().Where(
		tickettriage.ID(row.ID), tickettriage.StateEQ(tickettriage.StatePending), tickettriage.AttemptsEQ(row.Attempts),
	)
}

// result is what becomes of one row. Without an error the judgement is complete.
type result struct {
	judgement
	err         error
	duplicateOf string
	asked       bool // the model was
	usage       usage
	duration    time.Duration
}

// handle judges a claimed row and writes the result.
func (s *Service) handle(ctx context.Context, row *postgresql.TicketTriage) {
	if row.Edges.Ticket == nil {
		return // deleted after the row was read, which takes the row along
	}
	started := time.Now()
	var done result
	panicked := harukiBackground.GuardErr("judgement of a ticket", func() error {
		limited, cancel := context.WithTimeout(ctx, s.cfg.timeout)
		defer cancel()
		done = s.judge(limited, row.Edges.Ticket)
		return nil
	})
	if panicked != nil {
		done = result{err: failInternal}
	}
	if done.err != nil && ctx.Err() != nil {
		// Stopped by the shutdown: the next process may take the row at once.
		s.release(ctx, row)
		return
	}
	done.duration = time.Since(started)
	s.finish(ctx, row, done)
}

func (s *Service) judge(ctx context.Context, created *postgresql.Ticket) result {
	message, err := s.firstMessage(ctx, created)
	if err != nil {
		return result{err: s.internal("read a ticket", err)}
	}
	done := result{duplicateOf: s.findOriginal(ctx, created, message)}
	if done.err = s.admit(ctx, created.CreatorUserID); done.err != nil {
		return done
	}
	text := ticketText{Subject: created.Subject, Message: message}
	if created.Category != nil {
		text.Category = *created.Category
	}
	done.asked = true
	done.judgement, done.usage, done.err = s.model.judge(ctx, text, created.Priority == ticket.PriorityUrgent)
	return done
}

// judge asks the model about the ticket and applies the rules to its answer.
func (m *model) judge(ctx context.Context, text ticketText, urgent bool) (judgement, usage, error) {
	prompt, err := text.prompt()
	if err != nil {
		return judgement{}, usage{}, failInternal
	}
	content, used, err := m.complete(ctx, systemPrompt, prompt)
	if err != nil {
		return judgement{}, used, err
	}
	judged, err := parseAnswer(content)
	if err != nil {
		return judgement{}, used, err
	}
	judged.action = decide(text, urgent, judged)
	return judged, used, nil
}

func (s *Service) firstMessage(ctx context.Context, of *postgresql.Ticket) (string, error) {
	first, err := s.db.TicketMessage.Query().
		Where(ticketmessage.TicketIDEQ(of.ID), ticketmessage.SenderRoleEQ(ticketmessage.SenderRoleUser)).
		Order(ticketmessage.ByID()).First(ctx)
	if err != nil {
		return "", err
	}
	return first.Message, nil
}

// findOriginal returns the public ID of a recent ticket of the same person that
// says nearly the same and is not finished. Not to find one is no failure.
func (s *Service) findOriginal(ctx context.Context, created *postgresql.Ticket, message string) string {
	earlier, err := s.db.Ticket.Query().
		Where(ticket.CreatorUserIDEQ(created.CreatorUserID), ticket.IDLT(created.ID),
			ticket.CreatedAtGTE(created.CreatedAt.Add(-duplicateWindow)),
			ticket.StatusIn(ticket.StatusOpen, ticket.StatusPendingUser, ticket.StatusPendingAdmin)).
		Order(ticket.ByID(entsql.OrderDesc())).Limit(duplicateCandidates).All(ctx)
	for _, candidate := range earlier {
		var other string
		if other, err = s.firstMessage(ctx, candidate); err != nil {
			break
		}
		if nearlySame(created.Subject+"\n"+message, candidate.Subject+"\n"+other) {
			return candidate.TicketID
		}
	}
	if err != nil {
		_ = s.internal("look for an earlier ticket", err)
	}
	return ""
}

// admit counts the ticket against the daily limits. Without them nobody is asked:
// every ticket costs money, and anybody can write many.
func (s *Service) admit(ctx context.Context, userID string) error {
	if s.redis == nil || s.redis.Redis == nil {
		return failLimitsUnchecked
	}
	count, err := s.redis.IncrementWithTTL(ctx, s.redis.KeyBuilder().BuildTicketTriageUserKey(userID), limitWindow)
	if err != nil {
		return failLimitsUnchecked
	}
	if count > int64(s.cfg.perUser) {
		return failUserDailyLimit
	}
	count, err = s.redis.IncrementWithTTL(ctx, harukiRedis.BuildTicketTriageKey(), limitWindow)
	if err != nil {
		return failLimitsUnchecked
	}
	if count > int64(s.cfg.daily) {
		return failDailyLimit
	}
	return nil
}

func (s *Service) internal(doing string, err error) error {
	if !errors.Is(err, context.Canceled) {
		s.logger.Warnf("ticket triage failed to %s: %s", doing, redact.Cause(err))
	}
	return failInternal
}

// finish writes the result, unless another worker has the row by now or the
// ticket is gone.
func (s *Service) finish(ctx context.Context, row *postgresql.TicketTriage, done result) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
	defer cancel()
	update := s.owned(row).
		SetState(tickettriage.StateDone).SetSuggestedAction(done.action).
		SetTopic(done.topic).SetSummary(done.summary).SetLanguage(done.language).
		SetDurationMs(done.duration.Milliseconds()).SetPromptTokens(done.usage.PromptTokens).SetCompletionTokens(done.usage.CompletionTokens).
		SetDecidedAt(s.now()).ClearClaimedAt()
	code := ""
	if done.err != nil {
		code = string(failInternal)
		if known, ok := errors.AsType[failure](done.err); ok {
			code = string(known)
		}
		// What could not be judged is for a person.
		done.action = actionHuman
		update.SetState(tickettriage.StateFailed).SetSuggestedAction(actionHuman).SetErrorCode(code)
	}
	if len(done.missing) > 0 {
		update.SetMissingDetails(done.missing)
	}
	if done.duplicateOf != "" {
		update.SetDuplicateOf(done.duplicateOf)
	}
	if done.asked {
		update.SetModel(s.cfg.model).SetPromptVersion(promptVersion)
	}
	written, err := update.Save(ctx)
	if err != nil {
		_ = s.internal("write a result", err)
		return
	}
	if written == 0 {
		return
	}
	// Nothing of this comes from the text of the ticket.
	s.logger.Infof("ticket triage: ticket=%s topic=%s action=%s duration=%s error=%s",
		row.Edges.Ticket.TicketID, done.topic, done.action, done.duration.Round(time.Millisecond), code)
}

func (s *Service) release(ctx context.Context, row *postgresql.TicketTriage) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
	defer cancel()
	if _, err := s.owned(row).ClearClaimedAt().Save(ctx); err != nil {
		_ = s.internal("release a ticket", err)
	}
}
