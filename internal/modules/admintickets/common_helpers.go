package admintickets

import (
	"time"
)

const adminAuditActionTicketAssign = "admin.ticket.assign"

var adminNow = time.Now

func adminNowUTC() time.Time {
	return adminNow().UTC()
}
