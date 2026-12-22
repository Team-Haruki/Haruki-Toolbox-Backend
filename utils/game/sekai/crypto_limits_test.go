package sekai

import (
	"bytes"
	"encoding/binary"
	"errors"
	"runtime"
	"testing"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/msgpackcodec"
)

// repeatedMsgpack is {"a": [unit, unit, ...]}.
func repeatedMsgpack(unit []byte, count int) []byte {
	data := binary.BigEndian.AppendUint32([]byte{0x81, 0xa1, 'a', 0xdd}, uint32(count))
	return append(data, bytes.Repeat(unit, count)...)
}

// allocatedBy counts bytes, not time, and garbage collection does not lower it.
func allocatedBy(run func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	run()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// Without the limits each of these takes more than 1 GiB to decode.
func TestUnpackRefusesASmallPayloadThatDecodesIntoGigabytes(t *testing.T) {
	c := testServerCryptor()
	limits := msgpackcodec.DefaultLimits()
	for name, tc := range map[string]struct {
		unit  []byte
		count int
	}{
		"one-entry maps": {[]byte{0x81, 0xa0, 0xc0}, 3 * limits.MaxMaps},
		"empty maps":     {[]byte{0x80}, 10 * limits.MaxMaps},
		"nil":            {[]byte{0xc0}, 6 * limits.MaxValues},
		"empty arrays":   {[]byte{0x90}, 6 * limits.MaxValues},
	} {
		raw, err := c.Pack(repeatedMsgpack(tc.unit, tc.count), utils.SupportedDataUploadServerJP)
		if err != nil {
			t.Fatal(err)
		}
		admitted := false
		allocated := allocatedBy(func() {
			_, err = c.UnpackAdmitted(raw, utils.SupportedDataUploadServerJP, func(msgpackcodec.Size) error { admitted = true; return nil })
		})
		if refused, ok := errors.AsType[*msgpackcodec.LimitError](err); !ok || refused.Size.Values < tc.count || admitted {
			t.Errorf("%s: err = %v, admitted = %v", name, err, admitted)
		}
		// The decrypted copy is all it may cost.
		if limit := uint64(len(raw)) + 8<<20; allocated > limit {
			t.Errorf("%s: refusing %d bytes allocated %d bytes, want at most %d", name, len(raw), allocated, limit)
		}
	}
}

// Twice the largest real document, estimated from its size, still decodes.
func TestUnpackLeavesAMarginOverRealDocuments(t *testing.T) {
	unit := []byte{0x84, 0xa2, 'i', 'd', 0x01, 0xa6, 's', 't', 'a', 't', 'u', 's', 0xa8, 'u', 'n', 'l', 'o', 'c', 'k', 'e', 'd', 0xa2, 'a', 't', 0xc0, 0xa1, 'n', 0x02}
	data := repeatedMsgpack(unit, 2*130_000)
	size, err := msgpackcodec.ValidateGenericDecode(data, msgpackcodec.Limits{})
	limits := msgpackcodec.DefaultLimits()
	if err != nil || size.Maps*3 > limits.MaxMaps || size.Values*4 > limits.MaxValues {
		t.Fatalf("size = %+v, %v, limits %+v", size, err, limits)
	}
	if _, err := UnpackMsgpack(repeatedMsgpack(unit, 1000), msgpackcodec.Limits{}); err != nil {
		t.Fatal(err)
	}
}

func TestServerCryptorEnforcesItsConfiguredLimits(t *testing.T) {
	c := testServerCryptor()
	if c.DecodeLimits() != msgpackcodec.DefaultLimits() {
		t.Fatalf("limits = %+v, want the defaults", c.DecodeLimits())
	}
	raw, err := c.Pack(repeatedMsgpack([]byte{0x80}, 4), utils.SupportedDataUploadServerJP)
	if err != nil {
		t.Fatal(err)
	}
	for maps, want := range map[int]bool{4: false, 5: true} {
		c.limits = msgpackcodec.Limits{MaxMaps: maps}
		if _, err := c.Unpack(raw, utils.SupportedDataUploadServerJP); (err == nil) != want {
			t.Errorf("%d maps allowed: err = %v", maps, err)
		}
	}
	stop := errors.New("no")
	c.limits = msgpackcodec.Limits{}
	if _, err := c.UnpackAdmitted(raw, utils.SupportedDataUploadServerJP, func(size msgpackcodec.Size) error {
		if size.Maps != 5 {
			t.Errorf("admission saw %+v", size)
		}
		return stop
	}); !errors.Is(err, stop) {
		t.Fatalf("err = %v, want the one of the admission", err)
	}
}
