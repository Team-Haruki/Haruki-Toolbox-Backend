package schema

import (
	"strings"
	"testing"

	"entgo.io/ent"
)

// The request handlers count characters. A limit in bytes would refuse Chinese
// text that they accepted.
func TestTypedTextLimitsCountCharacters(t *testing.T) {
	for _, tc := range []struct {
		def   interface{ Fields() []ent.Field }
		name  string
		limit int
	}{
		{Ticket{}, "subject", 200},
		{Ticket{}, "category", 64},
		{TicketMessage{}, "message", 4000},
		{FriendLink{}, "name", 100},
		{FriendLink{}, "description", 300},
		{Group{}, "group", 64},
	} {
		accepts := func(value string) bool {
			for _, f := range tc.def.Fields() {
				d := f.Descriptor()
				if d.Name != tc.name {
					continue
				}
				for _, v := range d.Validators {
					if v.(func(string) error)(value) != nil {
						return false
					}
				}
				return true
			}
			t.Fatalf("%T has no field %s", tc.def, tc.name)
			return false
		}
		if !accepts(strings.Repeat("字", tc.limit)) {
			t.Errorf("%T.%s refuses %d characters", tc.def, tc.name, tc.limit)
		}
		if accepts(strings.Repeat("字", tc.limit+1)) {
			t.Errorf("%T.%s accepts %d characters", tc.def, tc.name, tc.limit+1)
		}
	}
}
