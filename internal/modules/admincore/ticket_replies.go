package admincore

import (
	"errors"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticket"
)

// What the audit log calls replies to tickets, written in the admin pages or by a
// support agent.
const (
	AuditTicketReply  = "admin.ticket.message.append"
	AuditTicketStatus = "admin.ticket.status.update"
	AuditTargetTicket = "ticket"
)

// TicketReply is what an administrator answers to a ticket. The module tickets
// stores it.
type TicketReply struct {
	ActorUserID string
	ActorRole   string
	Message     string
	// Internal replies are for administrators only.
	Internal bool
	// Status is set together with the reply. "" leaves the ticket waiting for the
	// user, or closed if it is.
	Status ticket.Status
	// ExpectedLastMessageID and ExpectedStatus refuse the reply once the ticket has
	// others. 0 and "" are for any.
	ExpectedLastMessageID int
	ExpectedStatus        ticket.Status
	// ViaAgent marks what a support agent writes for the administrator.
	ViaAgent bool
}

var (
	ErrTicketChanged      = errors.New("the ticket has another last message or status")
	ErrTicketReplyInvalid = errors.New("the reply cannot be sent")
	// ErrTicketReplyUnknown is the only error after which the reply may be there.
	ErrTicketReplyUnknown = errors.New("it is not known whether the reply was stored")
)
