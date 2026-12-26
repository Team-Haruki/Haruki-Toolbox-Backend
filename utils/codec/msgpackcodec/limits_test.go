package msgpackcodec

import (
	"bytes"
	"encoding/binary"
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

// Text is stored as JSON, where some of it is longer than here. The estimate
// decides how many documents are processed at a time, so it has to count that:
// for keys and values, and for every length header.
func TestSizeCountsTextAsItIsStored(t *testing.T) {
	str32 := func(n int, c string) []byte {
		return append(binary.BigEndian.AppendUint32([]byte{msgpackStr32}, uint32(n)), strings.Repeat(c, n)...)
	}
	str16 := append([]byte{msgpackStr16, 1, 0}, strings.Repeat("\"", 256)...)
	str8 := append([]byte{msgpackStr8, 40}, strings.Repeat("\x02", 40)...)
	for name, tc := range map[string]struct {
		value []byte
		extra int
	}{
		"plain":              {str32(5000, "a"), 0},
		"control characters": {str32(5000, "\x01"), 5 * 5000},
		"quotes":             {str16, 256},
		"short":              {str8, 5 * 40},
		"fixed":              {[]byte{msgpackFixStrMin | 2, '\\', 0x1f}, 6},
		"binary":             {append([]byte{msgpackBin8, 30}, make([]byte, 30)...), 10},
		"binary, 16 bits":    {append([]byte{msgpackBin16, 1, 0x2c}, make([]byte, 300)...), 100},
		"binary, 32 bits":    {append([]byte{msgpackBin32, 0, 0, 1, 0x2c}, make([]byte, 300)...), 100},
	} {
		size, err := ValidateGenericDecode(tc.value, Limits{})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if want := len(tc.value) + scalarHeapBytes + tc.extra; size.Memory != want {
			t.Errorf("%s: memory = %d, want %d", name, size.Memory, want)
		}
	}
	key := append(append([]byte{msgpackFixMapMin | 1}, str8...), 0x01)
	size, err := ValidateGenericDecode(key, Limits{})
	if want := len(key) + 3*scalarHeapBytes + mapHeapBytes(1) + 5*40; err != nil || size.Memory != want {
		t.Errorf("key: memory = %d, want %d, %v", size.Memory, want, err)
	}
}
