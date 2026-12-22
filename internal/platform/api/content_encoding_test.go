package api

import "testing"

func TestIdentityContentEncoding(t *testing.T) {
	for _, tc := range []struct {
		fields []string
		want   bool
	}{
		{nil, true},
		{[]string{""}, true},
		{[]string{"identity"}, true},
		{[]string{"Identity, identity"}, true},
		{[]string{"gzip"}, false},
		{[]string{"identity", "br"}, false},
		{[]string{"identity, deflate"}, false},
	} {
		fields := make([][]byte, len(tc.fields))
		for i, f := range tc.fields {
			fields[i] = []byte(f)
		}
		if got := identityContentEncoding(fields); got != tc.want {
			t.Errorf("identityContentEncoding(%q) = %v, want %v", tc.fields, got, tc.want)
		}
	}
}
