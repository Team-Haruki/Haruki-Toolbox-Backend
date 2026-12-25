package jsonvalue

import (
	json "encoding/json/v2"
	"math/rand/v2"
	"strings"
	"testing"
)

// The count has to be what the encoder writes, for every character, at every
// place within the eight bytes that are looked at together.
func TestEscapeBytesMatchesTheEncoder(t *testing.T) {
	check := func(text string) {
		t.Helper()
		encoded, err := json.Marshal(text)
		if err != nil {
			t.Fatal(err)
		}
		want := len(encoded) - len(text) - 2
		if got := EscapeBytes([]byte(text)); got != want {
			t.Fatalf("EscapeBytes(%q) = %d, want %d", text, got, want)
		}
		if got := EscapeStringBytes(text); got != want {
			t.Fatalf("EscapeStringBytes(%q) = %d, want %d", text, got, want)
		}
	}
	runes := []rune{0x7f, 0x80, 0xa0, 0x2028, 0x2029, 0xfffd, 'é', 'ミ', '😀', '<', '>', '&', '/', ' ', '!', '#', '[', ']', 0x1f, 0x20}
	for c := range rune(0x80) {
		runes = append(runes, c)
	}
	for _, r := range runes {
		for before := range 9 {
			check(strings.Repeat("a", before) + string(r) + strings.Repeat("ミ", 3))
		}
		check(strings.Repeat(string(r), 3000))
	}
	random := rand.New(rand.NewPCG(1, 2))
	for range 2000 {
		text := make([]rune, random.IntN(40))
		for i := range text {
			text[i] = runes[random.IntN(len(runes))]
		}
		check(string(text))
	}
	check("")
}
