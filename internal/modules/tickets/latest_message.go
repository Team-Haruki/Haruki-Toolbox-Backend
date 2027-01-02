package tickets

import (
	"context"

	"entgo.io/ent/dialect/sql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticketmessage"
)

// LoadLatestMessages gives each ticket the last message that an administrator of
// this role may see, as its only loaded one. A limit on messages that are loaded
// together with tickets would hold for all tickets together.
func LoadLatestMessages(ctx context.Context, db *postgresql.Client, actorRole string, rows ...*postgresql.Ticket) error {
	if len(rows) == 0 {
		return nil
	}
	byID := make(map[int]*postgresql.Ticket, len(rows))
	ids := make([]any, len(rows))
	for i, row := range rows {
		byID[row.ID], ids[i] = row, row.ID
	}
	messages, err := db.TicketMessage.Query().Where(latestVisibleMessages(actorRole, ids)).All(ctx)
	if err != nil {
		return err
	}
	for _, message := range messages {
		byID[message.TicketID].Edges.Messages = []*postgresql.TicketMessage{message}
	}
	return nil
}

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
