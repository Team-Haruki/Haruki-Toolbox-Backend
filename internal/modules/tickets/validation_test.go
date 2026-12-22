package tickets

import (
	"errors"
	"strings"
	"testing"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticket"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticketmessage"
)

func TestSharedTicketValidation(t *testing.T) {
	priority, err := ParsePriority("", ticket.PriorityNormal)
	if err != nil || priority != ticket.PriorityNormal {
		t.Fatalf("default priority = %q, %v", priority, err)
	}
	if _, err := ParsePriority("invalid", ""); !errors.Is(err, ErrInvalidPriority) {
		t.Fatalf("invalid priority error = %v", err)
	}

	status, err := ParseStatus(" Pending_User ")
	if err != nil || status != ticket.StatusPendingUser {
		t.Fatalf("status = %q, %v", status, err)
	}
	if _, err := ParseStatus("done"); !errors.Is(err, ErrInvalidStatus) {
		t.Fatalf("invalid status error = %v", err)
	}

	message, err := NormalizeMessage("  hello  ")
	if err != nil || message != "hello" {
		t.Fatalf("message = %q, %v", message, err)
	}
	if _, err := NormalizeMessage(strings.Repeat("你", MaxMessageRunes+1)); !errors.Is(err, ErrMessageLength) {
		t.Fatalf("long message error = %v", err)
	}
}

func TestTicketSchemaLimitsMatchRequestLimits(t *testing.T) {
	for _, tc := range []struct {
		field    string
		limit    int
		validate func(string) error
	}{
		{"category", MaxCategoryRunes, ticket.CategoryValidator},
		{"subject", MaxSubjectRunes, ticket.SubjectValidator},
		{"message", MaxMessageRunes, ticketmessage.MessageValidator},
	} {
		if err := tc.validate(strings.Repeat("你", tc.limit)); err != nil {
			t.Errorf("%s with %d characters: %v", tc.field, tc.limit, err)
		}
		if err := tc.validate(strings.Repeat("你", tc.limit+1)); err == nil {
			t.Errorf("%s with %d characters was accepted", tc.field, tc.limit+1)
		}
	}
}
