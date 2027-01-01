package msgpackcodec

import (
	"strings"
	"testing"
)

func TestValidateMaxDepthRejectsDeepNesting(t *testing.T) {
	// A long run of fixarray-of-1 headers is exactly the payload that drives the
	// shamaton decoder into a fatal stack overflow. It must be rejected here.
	data := make([]byte, 5000)
	for i := range data {
		data[i] = msgpackFixArrMin | 0x01 // 0x91
	}
	data = append(data, msgpackNil)

	if err := ValidateMaxDepth(data, DefaultMaxUploadDepth); err == nil {
		t.Fatalf("expected deeply nested payload to be rejected")
	} else if !strings.Contains(err.Error(), "depth") {
		t.Fatalf("expected depth error, got: %v", err)
	}
}

func TestValidateMaxDepthAcceptsNormalPayload(t *testing.T) {
	// {"a": [1, 2], "b": "x"} — a realistic shallow structure.
	data := []byte{
		msgpackFixMapMin | 0x02,
		msgpackFixStrMin | 0x01, 'a',
		msgpackFixArrMin | 0x02, 0x01, 0x02,
		msgpackFixStrMin | 0x01, 'b',
		msgpackFixStrMin | 0x01, 'x',
	}
	if err := ValidateMaxDepth(data, DefaultMaxUploadDepth); err != nil {
		t.Fatalf("expected normal payload to validate, got: %v", err)
	}
}

func TestValidateMaxDepthRejectsOversizedArrayHeader(t *testing.T) {
	// array32 claiming ~4 billion elements with no payload must be rejected
	// before any allocation.
	data := []byte{msgpackArray32, 0xff, 0xff, 0xff, 0xff}
	if err := ValidateMaxDepth(data, DefaultMaxUploadDepth); err == nil {
		t.Fatalf("expected oversized array header to be rejected")
	}
}

func TestValidateMaxDepthRejectsTrailingBytes(t *testing.T) {
	data := []byte{msgpackNil, msgpackNil}
	if err := ValidateMaxDepth(data, DefaultMaxUploadDepth); err == nil {
		t.Fatalf("expected trailing-bytes payload to be rejected")
	}
}

func TestValidateGenericDecodeRejectsNestedNonComparableMapKeys(t *testing.T) {
	tests := []struct {
		name string
		key  []byte
	}{
		{name: "binary8", key: []byte{msgpackBin8, 0}},
		{name: "binary16", key: []byte{msgpackBin16, 0, 0}},
		{name: "binary32", key: []byte{msgpackBin32, 0, 0, 0, 0}},
		{name: "array", key: []byte{msgpackFixArrMin}},
		{name: "map", key: []byte{msgpackFixMapMin}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A one-item array containing a map with the supplied key.
			data := append([]byte{msgpackFixArrMin | 1, msgpackFixMapMin | 1}, tt.key...)
			data = append(data, msgpackNil)
			if err := ValidateMaxDepth(data, DefaultMaxUploadDepth); err != nil {
				t.Fatalf("test input is structurally invalid: %v", err)
			}
			if _, err := ValidateGenericDecode(data, Limits{}); err == nil || !strings.Contains(err.Error(), "unsupported generic map key") {
				t.Fatalf("expected a map key validation error, got %v", err)
			}
		})
	}
}

// A generic document is decoded by the dependency, which knows no ext type but
// the timestamp. The structure of any ext value is valid, and a typed
// destination may have a decoder for it.
func TestValidateGenericDecodeRejectsExtValuesButTimestamps(t *testing.T) {
	payload := make([]byte, 16)
	for name, head := range map[string][]byte{
		"fixext1":  {msgpackFixExt1},
		"fixext2":  {msgpackFixExt2},
		"fixext4":  {msgpackFixExt4},
		"fixext8":  {msgpackFixExt8},
		"fixext16": {msgpackFixExt16},
		"ext8":     {msgpackExt8, 16},
		"ext16":    {msgpackExt16, 0, 16},
		"ext32":    {msgpackExt32, 0, 0, 0, 16},
	} {
		size := map[byte]int{msgpackFixExt1: 1, msgpackFixExt2: 2, msgpackFixExt4: 4, msgpackFixExt8: 8}[head[0]]
		if size == 0 {
			size = 16
		}
		for _, test := range []struct {
			extType byte
			refused bool
		}{{5, true}, {0, true}, {0x80, true}, {0xff, false}} {
			// A map with one array, which has the value.
			data := append([]byte{msgpackFixMapMin | 1, 0xa1, 'k', msgpackFixArrMin | 1}, head...)
			data = append(append(data, test.extType), payload[:size]...)
			if err := ValidateMaxDepth(data, DefaultMaxUploadDepth); err != nil {
				t.Fatalf("%s, type %d: the structure: %v", name, int8(test.extType), err)
			}
			_, err := ValidateGenericDecode(data, Limits{})
			if refused := err != nil && strings.Contains(err.Error(), "unsupported ext type"); refused != test.refused {
				t.Errorf("%s, type %d: %v, want refused: %t", name, int8(test.extType), err, test.refused)
			}
			if _, err := ValidateGenericDecode(data[:len(data)-1], Limits{}); err == nil {
				t.Errorf("%s, type %d: a value that is cut short was accepted", name, int8(test.extType))
			}
		}
	}
}
