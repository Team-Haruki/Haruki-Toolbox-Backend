package identity

import "testing"

func TestNormalizeEmail(t *testing.T) {
	got := NormalizeEmail("  Foo.Bar+tag@Example.COM  ")
	want := "foo.bar+tag@example.com"
	if got != want {
		t.Fatalf("NormalizeEmail() = %q, want %q", got, want)
	}
}

func TestConfirmedEmail(t *testing.T) {
	for stored, want := range map[string]string{
		"a@example.test":                     "a@example.test",
		"a@unconfirmed.invalid.example.test": "a@unconfirmed.invalid.example.test",
		"":                                   "",
		UnconfirmedEmail("1234567890"):       "",
		" 1234567890@Unconfirmed.INVALID ":   "",
	} {
		if got := ConfirmedEmail(stored); got != want {
			t.Errorf("ConfirmedEmail(%q) = %q, want %q", stored, got, want)
		}
	}
	if UnconfirmedEmail("1") == UnconfirmedEmail("2") {
		t.Error("two accounts share a stand-in, which the unique column refuses")
	}
}
