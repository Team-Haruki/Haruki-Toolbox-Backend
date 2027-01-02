package tickets

import (
	"context"
	"errors"
	"fmt"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailnotify"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticket"
	harukiSMTP "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"
)

// ErrMailQueueFull is returned in place of storing a reply that no mail would
// tell the user of.
var ErrMailQueueFull = errors.New("no place in the mail queue")

// AdminReplies stores the replies of administrators and tells the user by mail.
type AdminReplies struct {
	Service
	mail         MailSender
	notification NotificationConfig
}

// NewAdminReplies sends no mail without a client.
func NewAdminReplies(service Service, client *harukiSMTP.HarukiSMTPClient, notification NotificationConfig) AdminReplies {
	replies := AdminReplies{Service: service, notification: notification}
	if client != nil {
		replies.mail = client
	}
	return replies
}

// Reply stores the reply to a ticket that the administrator may see, and returns
// it with the status that the ticket has now.
func (r AdminReplies) Reply(ctx context.Context, row *postgresql.Ticket, reply adminCoreModule.TicketReply) (*postgresql.TicketMessage, ticket.Status, error) {
	var notification *mailnotify.Reservation
	if !reply.Internal && r.mail != nil {
		if notification = mailnotify.ReserveTicket(); notification == nil {
			return nil, "", ErrMailQueueFull
		}
		defer notification.Cancel()
	}
	message, status, err := r.AppendAdminMessage(ctx, row, reply)
	if err != nil {
		return nil, "", err
	}
	if notification != nil {
		// Off the request path: the outcome of sending is only logged. BuildEvent
		// clones every string that came with the request.
		event := BuildEvent(row, reply.ActorUserID, reply.Message, r.mail, r.notification)
		event.Ticket.Status = status
		notification.Send(func(ctx context.Context) {
			NotifyUserOfAdminReply(ctx, r.db, event)
		})
	}
	return message, status, nil
}

// SendAgentReply is Reply for a support agent, to a ticket that it can read.
func (r AdminReplies) SendAgentReply(ctx context.Context, ticketID string, reply adminCoreModule.TicketReply) (*postgresql.TicketMessage, ticket.Status, error) {
	row, reply, err := r.agentReply(ctx, ticketID, reply)
	if err != nil {
		return nil, "", err
	}
	return r.Reply(ctx, row, reply)
}

// CheckAgentReply returns the status of the ticket and the one it would have after
// SendAgentReply, or the error that would have. It writes nothing.
func (r AdminReplies) CheckAgentReply(ctx context.Context, ticketID string, reply adminCoreModule.TicketReply) (now, after ticket.Status, err error) {
	row, reply, err := r.agentReply(ctx, ticketID, reply)
	if err != nil {
		return "", "", err
	}
	if err := checkLastMessage(ctx, r.db, row, reply); err != nil {
		return row.Status, "", err
	}
	if after = statusAfter(row.Status, reply); after == "" {
		after = row.Status
	}
	return row.Status, after, nil
}

func (r AdminReplies) agentReply(ctx context.Context, ticketID string, reply adminCoreModule.TicketReply) (*postgresql.Ticket, adminCoreModule.TicketReply, error) {
	message, err := NormalizeMessage(reply.Message)
	if err != nil {
		return nil, reply, fmt.Errorf("%w: %w", adminCoreModule.ErrTicketReplyInvalid, err)
	}
	reply.Message, reply.ViaAgent = message, true
	row, err := r.agentTickets(reply.ActorRole).Where(ticket.TicketIDEQ(ticketID)).Only(ctx)
	return row, reply, err
}
