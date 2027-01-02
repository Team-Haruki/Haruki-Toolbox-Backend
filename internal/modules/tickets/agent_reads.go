package tickets

import (
	"context"
	"time"

	"entgo.io/ent/dialect/sql"
	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticket"
)

// The support agent reads what the administrator it acts for may read, except
// that the tickets a super administrator has opened do not exist for it.
func (s Service) agentTickets(actorRole string) *postgresql.TicketQuery {
	return s.db.Ticket.Query().Where(LimitAdminTicketVisibility(actorRole), notOfSuperAdmin)
}

func notOfSuperAdmin(s *sql.Selector) {
	s.Where(sql.Not(adminCoreModule.HasSuperAdminReference(s, ticket.FieldCreatorUserID)))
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
	if err != nil {
		return nil, err
	}
	return rows, LoadLatestMessages(ctx, s.db, actorRole, rows...)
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

// AgentTicketIDs returns those of the ticket IDs that exist.
func (s Service) AgentTicketIDs(ctx context.Context, actorRole string, ticketIDs []string) ([]string, error) {
	return s.agentTickets(actorRole).Where(ticket.TicketIDIn(ticketIDs...)).Select(ticket.FieldTicketID).Strings(ctx)
}

// AgentTicketsOf returns the tickets these users have opened, the newest first.
func (s Service) AgentTicketsOf(ctx context.Context, actorRole string, creatorIDs []string) ([]*postgresql.Ticket, error) {
	return s.agentTickets(actorRole).
		Where(ticket.CreatorUserIDIn(creatorIDs...)).
		Order(ticket.ByCreatedAt(sql.OrderDesc()), ticket.ByID(sql.OrderDesc())).
		Select(ticket.FieldID, ticket.FieldTicketID, ticket.FieldCreatorUserID, ticket.FieldStatus, ticket.FieldCreatedAt).
		All(ctx)
}
