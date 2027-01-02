package tickets

import (
	"context"
	"time"

	"entgo.io/ent/dialect/sql"
	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticket"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticketmessage"
)

// The support agent reads what the administrator it acts for may read, except
// that the tickets a super administrator has opened do not exist for it.
func (s Service) agentTickets(actorRole string) *postgresql.TicketQuery {
	return s.db.Ticket.Query().Where(LimitAdminTicketVisibility(actorRole), func(s *sql.Selector) {
		s.Where(sql.Not(adminCoreModule.HasSuperAdminReference(s, ticket.FieldCreatorUserID)))
	})
}

// AgentTicketChanges returns tickets in the order of their last change, each with
// its last message: those changed after since, and those changed at that time that
// come after the ticket afterID. The oldest change comes first, so a ticket that
// changes while the pages are read comes again, where the other order would leave
// it out.
func (s Service) AgentTicketChanges(ctx context.Context, actorRole string, unfinished bool, since time.Time, afterID, limit int) ([]*postgresql.Ticket, error) {
	query := s.agentTickets(actorRole)
	if unfinished {
		query.Where(ticket.StatusNotIn(ticket.StatusResolved, ticket.StatusClosed))
	}
	if !since.IsZero() {
		query.Where(ticket.Or(ticket.UpdatedAtGT(since), ticket.And(ticket.UpdatedAtEQ(since), ticket.IDGT(afterID))))
	}
	rows, err := query.Order(ticket.ByUpdatedAt(), ticket.ByID()).Limit(limit).All(ctx)
	if err != nil || len(rows) == 0 {
		return rows, err
	}
	byID := make(map[int]*postgresql.Ticket, len(rows))
	ids := make([]any, len(rows))
	for i, row := range rows {
		byID[row.ID], ids[i] = row, row.ID
	}
	messages, err := s.db.TicketMessage.Query().Where(latestVisibleMessages(actorRole, ids)).All(ctx)
	if err != nil {
		return nil, err
	}
	for _, message := range messages {
		byID[message.TicketID].Edges.Messages = []*postgresql.TicketMessage{message}
	}
	return rows, nil
}

// latestVisibleMessages selects the last message of each of these tickets. A
// limit on messages that are loaded together with tickets would hold for all
// tickets together.
func latestVisibleMessages(actorRole string, ticketIDs []any) func(*sql.Selector) {
	return func(s *sql.Selector) {
		messages := sql.Dialect(s.Dialect()).Table(ticketmessage.Table).As("candidates")
		ranked := sql.Dialect(s.Dialect()).Select(messages.C(ticketmessage.FieldID)).From(messages).
			AppendSelectExprAs(sql.RowNumber().PartitionBy(messages.C(ticketmessage.FieldTicketID)).
				OrderBy(sql.Desc(messages.C(ticketmessage.FieldCreatedAt)), sql.Desc(messages.C(ticketmessage.FieldID))), "place").
			Where(sql.In(messages.C(ticketmessage.FieldTicketID), ticketIDs...))
		LimitAdminMessageVisibility(actorRole)(ranked)
		ranked.As("ranked")
		s.Where(sql.In(s.C(ticketmessage.FieldID),
			sql.Dialect(s.Dialect()).Select(ranked.C(ticketmessage.FieldID)).From(ranked).Where(sql.EQ(ranked.C("place"), 1))))
	}
}

// AgentTicket returns a ticket with its latest messages, the oldest of them
// first, and whether there are older ones.
func (s Service) AgentTicket(ctx context.Context, actorRole, ticketID string) (row *postgresql.Ticket, older bool, err error) {
	row, err = s.agentTickets(actorRole).Where(ticket.TicketIDEQ(ticketID)).Only(ctx)
	if err != nil {
		return nil, false, err
	}
	messages, next, err := ReadMessagePage(ctx, row.QueryMessages().Where(LimitAdminMessageVisibility(actorRole)), 0)
	if err != nil {
		return nil, false, err
	}
	row.Edges.Messages = messages
	return row, next != 0, nil
}

// AgentTicketsOf returns the tickets these users have opened, the newest first.
func (s Service) AgentTicketsOf(ctx context.Context, actorRole string, creatorIDs []string) ([]*postgresql.Ticket, error) {
	return s.agentTickets(actorRole).
		Where(ticket.CreatorUserIDIn(creatorIDs...)).
		Order(ticket.ByCreatedAt(sql.OrderDesc()), ticket.ByID(sql.OrderDesc())).
		Select(ticket.FieldID, ticket.FieldTicketID, ticket.FieldCreatorUserID, ticket.FieldStatus, ticket.FieldCreatedAt).
		All(ctx)
}
