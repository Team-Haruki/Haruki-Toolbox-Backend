package usertickets

import (
	"context"

	ticketsModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/tickets"
	userCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
)

// Triage takes a first look at new tickets after they have been created. Nothing
// that goes wrong in it reaches the person who creates one, so that no method
// returns an error.
type Triage interface {
	// Wanted reports whether new tickets are judged at the moment. It needs a
	// database connection of its own: call it before the transaction begins.
	Wanted(ctx context.Context) bool
	// Record notes in the transaction that creates the ticket that it is to be
	// judged. Whatever happens, the transaction stays usable.
	Record(ctx context.Context, tx *postgresql.Tx, ticketID int)
	// Wake starts the work on recorded tickets. Call it after the commit.
	Wake()
}

// RegisterUserTicketRoutes takes a nil triage when nobody looks at new tickets.
func RegisterUserTicketRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, notificationConfig ticketsModule.NotificationConfig, triage Triage) {
	r := apiHelper.Router.Group("/api/user/:toolbox_user_id/tickets", userCoreModule.RouteHandlers(userCoreModule.RequireAuthenticatedSelf(apiHelper, "toolbox_user_id"))...)
	r.Get("/", handleListOwnTickets(apiHelper))
	r.Post("/", handleCreateOwnTicket(apiHelper, notificationConfig, triage))
	r.Get("/:ticket_id", handleGetOwnTicketDetail(apiHelper))
	r.Post("/:ticket_id/messages", handleAppendOwnTicketMessage(apiHelper, notificationConfig))
	r.Post("/:ticket_id/close", handleCloseOwnTicket(apiHelper))
}
