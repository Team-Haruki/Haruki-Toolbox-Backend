package story

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestStoredErrorIsCutBetweenCharacters(t *testing.T) {
	long := strings.Repeat("a", maxStoredError-1)
	for _, tc := range []struct{ name, message, want string }{
		{"short", "模型拒绝了这段文本", "模型拒绝了这段文本"},
		{"character across the limit", long + "翻译", long},
		{"character before the limit", long[2:] + "翻译", long[2:] + "翻"},
		{"already cut elsewhere", "llm HTTP 400: 翻译"[:len("llm HTTP 400: 翻译")-1] + "\x00", "llm HTTP 400: 翻"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newStoryDB(t)
			s := &Service{db: db}
			cause := errors.New(tc.message)
			if err := s.saveFailure(t.Context(), "episode", cause); err != cause {
				t.Fatalf("saveFailure = %v", err)
			}
			got := db.StoryTranslation.Query().OnlyX(t.Context()).Error
			if got != tc.want || !utf8.ValidString(got) {
				t.Fatalf("stored %d bytes ending in %q, want %d", len(got), got[max(0, len(got)-12):], len(tc.want))
			}
		})
	}
}
