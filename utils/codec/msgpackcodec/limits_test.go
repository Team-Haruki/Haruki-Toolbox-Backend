package msgpackcodec

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestValidateGenericDecodeCountsEverythingThatIsDecoded(t *testing.T) {
	for name, tc := range map[string]struct {
		data         []byte
		values, maps int
	}{
		"nil":               {[]byte{0xc0}, 1, 0},
		"empty map":         {[]byte{0x80}, 1, 1},
		"empty array":       {[]byte{0x90}, 1, 0},
		"a key counts":      {[]byte{0x81, 0xa1, 'k', 0xc0}, 3, 1},
		"array of nil":      {[]byte{0x93, 0xc0, 0xc0, 0xc0}, 4, 0},
		"array of {'':nil}": {[]byte{0x92, 0x81, 0xa0, 0xc0, 0x81, 0xa0, 0xc0}, 7, 2},
		"nested empty maps": {[]byte{0x81, 0xa1, 'k', 0x92, 0x80, 0x80}, 5, 3},
		"map16 and array16": {[]byte{0xde, 0, 1, 0x01, 0xdc, 0, 1, 0x80}, 4, 2},
		"map32 and array32": {[]byte{0xdf, 0, 0, 0, 1, 0x01, 0xdd, 0, 0, 0, 1, 0x80}, 4, 2},
	} {
		size, err := ValidateGenericDecode(tc.data, Limits{})
		size.Memory, size.Restored = 0, 0 // see TestDocumentCostCoversTheDecodedDocument
		if want := (Size{Bytes: len(tc.data), Values: tc.values, Maps: tc.maps}); err != nil || size != want {
			t.Errorf("%s: size %+v, %v, want %+v", name, size, err, want)
		}
		if _, err := ValidateGenericDecode(tc.data, Limits{MaxValues: tc.values, MaxMaps: max(1, tc.maps)}); err != nil {
			t.Errorf("%s: refused at the limit: %v", name, err)
		}
		for _, limits := range []Limits{{MaxValues: tc.values - 1}, {MaxMaps: tc.maps - 1}} {
			if limits.MaxValues <= 0 && limits.MaxMaps <= 0 {
				continue // would mean the default
			}
			var refused *LimitError
			if _, err := ValidateGenericDecode(tc.data, limits); !errors.As(err, &refused) || refused.Size.Values != tc.values || refused.Size.Maps != tc.maps {
				t.Errorf("%s over %+v: %v", name, limits, err)
			}
		}
	}
}

func TestLimitErrorTellsCountsAndNoContent(t *testing.T) {
	data := []byte{0x92, 0xa6, 's', 'e', 'c', 'r', 'e', 't', 0x80}
	_, err := ValidateGenericDecode(data, Limits{MaxValues: 2, MaxMaps: 5})
	if err == nil || err.Error() != "document of 9 bytes holds 3 values and 1 maps, over the limit of 2 values or 5 maps" {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatal("the error quotes the document")
	}
}

// A decoded document weighs about what it was estimated at before decoding.
func TestHeapBytesAgreesWithTheEstimateBeforeDecoding(t *testing.T) {
	rows := make([]any, 500)
	for i := range rows {
		rows[i] = map[string]any{"id": i, "name": strings.Repeat("n", i%40), "tags": []any{"a", nil, true, 1.5}}
	}
	data, err := Marshal(map[string]any{"rows": rows, "raw": bytes.Repeat([]byte{1}, 10_000)})
	if err != nil {
		t.Fatal(err)
	}
	size, err := ValidateGenericDecode(data, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if got := HeapBytes(decoded); got < size.Memory*3/4 || got > size.Memory*4/3 {
		t.Fatalf("HeapBytes = %d, estimated %d before decoding", got, size.Memory)
	}
}
