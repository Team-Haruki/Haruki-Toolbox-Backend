package authheader

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func TestParseTokenHash(t *testing.T) {
	t.Parallel()

	sum := strings.Repeat("ab", sha256.Size)
	for _, value := range []string{"", "  "} {
		if hash, err := ParseTokenHash("section.key", value); err != nil || hash.Enabled() {
			t.Errorf("%q: enabled %v err %v, want disabled", value, hash.Enabled(), err)
		}
	}
	for _, value := range []string{sum, strings.ToUpper(sum), " " + sum + "\n"} {
		if hash, err := ParseTokenHash("section.key", value); err != nil || !hash.Enabled() {
			t.Errorf("%q: enabled %v err %v, want enabled", value, hash.Enabled(), err)
		}
	}
	for _, value := range []string{sum[1:], sum + "a", "zz" + sum[2:], "plain-token"} {
		hash, err := ParseTokenHash("section.key", value)
		if err == nil || hash.Enabled() || !strings.Contains(err.Error(), "section.key") || strings.Contains(err.Error(), value) {
			t.Errorf("%q: enabled %v err %v, want an error that names the key only", value, hash.Enabled(), err)
		}
	}
}

func TestTokenHashAuthorize(t *testing.T) {
	t.Parallel()

	sum := sha256.Sum256([]byte("service-token"))
	hash, err := ParseTokenHash("section.key", hex.EncodeToString(sum[:]))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		headers []string
		want    string
	}{
		{"accepted", []string{"Bearer service-token"}, ""},
		{"no header", nil, "missing"},
		{"blank header", []string{" "}, "missing"},
		{"two headers", []string{"Bearer service-token", "Bearer service-token"}, "multiple"},
		{"other scheme", []string{"Basic c2VydmljZS10b2tlbg=="}, "malformed"},
		{"other token", []string{"Bearer service-tokeN"}, "mismatch"},
		{"the hash itself", []string{"Bearer " + hex.EncodeToString(sum[:])}, "mismatch"},
	} {
		headers := make([][]byte, len(tc.headers))
		for i, header := range tc.headers {
			headers[i] = []byte(header)
		}
		if got := hash.Authorize(headers); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := (TokenHash{}).Authorize([][]byte{[]byte("Bearer service-token")}); got != "mismatch" {
		t.Errorf("disabled hash answered %q, want mismatch", got)
	}
}
