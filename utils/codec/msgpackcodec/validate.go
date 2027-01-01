package msgpackcodec

import (
	"fmt"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsonvalue"
)

// DefaultMaxUploadDepth bounds container nesting for untrusted upload payloads.
// The shamaton msgpack decoder used on the upload path recurses once per nesting
// level with no depth limit, so a deeply nested payload (e.g. a long run of
// fixarray headers) triggers an unrecoverable Go stack-overflow fatal error that
// recover() cannot catch. Pre-validate structure before handing bytes to it.
const DefaultMaxUploadDepth = 256

// ValidateMaxDepth walks a msgpack byte stream and returns an error if its
// container nesting exceeds maxDepth, if a length header exceeds the remaining
// bytes, or if the bytes are otherwise malformed. It does not allocate the decoded
// values — it only skips them. Its own recursion is bounded by maxDepth, so it
// cannot overflow the stack while guarding against a decoder that would.
func ValidateMaxDepth(data []byte, maxDepth int) error {
	_, err := validateStructure(data, maxDepth, false)
	return err
}

// ValidateGenericDecode checks upload structure, rejects non-comparable keys in
// nested maps and ext values other than timestamps, and measures the document
// against limits. A binary key at the root can decode into a string-keyed map.
//
// The walk goes to the end before it compares, so that a refusal reports the
// whole size: it allocates nothing, and the payload is already bounded.
func ValidateGenericDecode(data []byte, limits Limits) (Size, error) {
	size, err := validateStructure(data, DefaultMaxUploadDepth, true)
	if err != nil {
		return size, err
	}
	if limits = limits.OrDefault(); size.Values > limits.MaxValues || size.Maps > limits.MaxMaps {
		return size, &LimitError{Size: size, Limits: limits}
	}
	return size, nil
}

// timestampExt is the one ext type that the decoder of the dependency knows.
const timestampExt = -1

// validateExt skips an ext value with n bytes after its type.
//
// A generic document has none but timestamps. The dependency decodes those into
// values of their own. What it makes of any other type depends on its version:
// an error, or a value that keeps a slice of the input, which the callers of
// ValidateGenericDecode hand back to a pool while the decoded document lives on.
func (d *structureValidator) validateExt(n int) error {
	start, err := d.reserve(n + 1) // +1 for the ext type byte
	if err != nil {
		return err
	}
	if extType := int8(d.data[start]); d.genericKeys && extType != timestampExt {
		return fmt.Errorf("unsupported ext type %d at offset %d", extType, start)
	}
	return nil
}

type structureValidator struct {
	cursor
	maxDepth    int
	genericKeys bool
	values      int
	maps        int
	memory      int
	restored    int
}

func validateStructure(data []byte, maxDepth int, genericKeys bool) (Size, error) {
	d := structureValidator{cursor: cursor{data: data}, maxDepth: maxDepth, genericKeys: genericKeys}
	err := d.validateValue(0, false)
	if err == nil && d.off != len(data) {
		err = fmt.Errorf("trailing bytes at offset %d", d.off)
	}
	return Size{
		Bytes: len(data), Values: d.values, Maps: d.maps,
		Memory: len(data) + d.memory, Restored: d.restored,
	}, err
}

func (d *structureValidator) validateValue(depth int, mapKey bool) error {
	if depth > d.maxDepth {
		return fmt.Errorf("maximum nesting depth %d exceeded", d.maxDepth)
	}
	b, err := d.readByte()
	if err != nil {
		return fmt.Errorf("read type byte: %w", err)
	}
	d.values++
	d.memory += scalarHeapBytes
	if mapKey && d.genericKeys && unsupportedGenericMapKey(b, depth) {
		return fmt.Errorf("unsupported generic map key type at offset %d", d.off-1)
	}

	switch {
	case b <= msgpackFixPosIntMax, b >= msgpackFixNegIntMin:
		return nil
	case b >= msgpackFixMapMin && b <= msgpackFixMapMax:
		return d.validateMap(int(b&0x0f), depth+1)
	case b >= msgpackFixArrMin && b <= msgpackFixArrMax:
		return d.validateArray(int(b&0x0f), depth+1)
	case b >= msgpackFixStrMin && b <= msgpackFixStrMax:
		return d.validateText(int(b & 0x1f))
	}

	switch b {
	case msgpackNil, msgpackFalse, msgpackTrue:
		return nil
	case msgpackUint8, msgpackInt8:
		_, err := d.reserve(1)
		return err
	case msgpackUint16, msgpackInt16:
		_, err := d.reserve(2)
		return err
	case msgpackFloat32, msgpackUint32, msgpackInt32:
		_, err := d.reserve(4)
		return err
	case msgpackFloat64, msgpackUint64, msgpackInt64:
		_, err := d.reserve(8)
		return err
	case msgpackStr8:
		n, err := d.readUint8()
		if err != nil {
			return err
		}
		return d.validateText(int(n))
	case msgpackStr16:
		n, err := d.readUint16()
		if err != nil {
			return err
		}
		return d.validateText(int(n))
	case msgpackStr32:
		n, err := d.readUint32()
		if err != nil {
			return err
		}
		return d.validateText(int(n))
	case msgpackBin8:
		n, err := d.readUint8()
		if err != nil {
			return err
		}
		return d.validateBinary(int(n))
	case msgpackBin16:
		n, err := d.readUint16()
		if err != nil {
			return err
		}
		return d.validateBinary(int(n))
	case msgpackBin32:
		n, err := d.readUint32()
		if err != nil {
			return err
		}
		return d.validateBinary(int(n))
	case msgpackExt8:
		n, err := d.readUint8()
		if err != nil {
			return err
		}
		return d.validateExt(int(n))
	case msgpackExt16:
		n, err := d.readUint16()
		if err != nil {
			return err
		}
		return d.validateExt(int(n))
	case msgpackExt32:
		n, err := d.readUint32()
		if err != nil {
			return err
		}
		return d.validateExt(int(n))
	case msgpackFixExt1:
		return d.validateExt(1)
	case msgpackFixExt2:
		return d.validateExt(2)
	case msgpackFixExt4:
		return d.validateExt(4)
	case msgpackFixExt8:
		return d.validateExt(8)
	case msgpackFixExt16:
		return d.validateExt(16)
	case msgpackArray16:
		n, err := d.readUint16()
		if err != nil {
			return err
		}
		return d.validateArray(int(n), depth+1)
	case msgpackArray32:
		n, err := d.readUint32()
		if err != nil {
			return err
		}
		return d.validateArray(int(n), depth+1)
	case msgpackMap16:
		n, err := d.readUint16()
		if err != nil {
			return err
		}
		return d.validateMap(int(n), depth+1)
	case msgpackMap32:
		n, err := d.readUint32()
		if err != nil {
			return err
		}
		return d.validateMap(int(n), depth+1)
	default:
		return fmt.Errorf("unsupported msgpack type byte: 0x%02x", b)
	}
}

func (d *structureValidator) validateText(n int) error {
	start, err := d.reserve(n)
	if err != nil {
		return err
	}
	d.memory += jsonvalue.EscapeBytes(d.data[start:d.off])
	return nil
}

// validateBinary counts the third that base64 adds.
func (d *structureValidator) validateBinary(n int) error {
	if _, err := d.reserve(n); err != nil {
		return err
	}
	d.memory += n / 3
	return nil
}

func (d *structureValidator) validateArray(n, depth int) error {
	// Each element consumes at least one byte, so a valid array of n elements
	// needs at least n remaining bytes; reject impossible lengths cheaply.
	if n < 0 || n > len(d.data)-d.off {
		return fmt.Errorf("array length %d exceeds remaining bytes %d", n, len(d.data)-d.off)
	}
	d.memory += sliceHeapBytes + n*slotHeapBytes
	d.restored += mapHeapBytes(min(n, maxRowColumns))
	for range n {
		if err := d.validateValue(depth, false); err != nil {
			return err
		}
	}
	return nil
}

func (d *structureValidator) validateMap(n, depth int) error {
	if n < 0 || n > d.remaining()/2 {
		return fmt.Errorf("map length %d exceeds remaining bytes %d", n, d.remaining())
	}
	d.maps++
	d.memory += mapHeapBytes(n)
	for range n {
		if err := d.validateValue(depth, true); err != nil {
			return err
		}
		if err := d.validateValue(depth, false); err != nil {
			return err
		}
	}
	return nil
}

func unsupportedGenericMapKey(marker byte, depth int) bool {
	switch marker {
	case msgpackBin8, msgpackBin16, msgpackBin32:
		return depth > 1
	case msgpackArray16, msgpackArray32, msgpackMap16, msgpackMap32:
		return true
	default:
		return marker >= msgpackFixMapMin && marker <= msgpackFixArrMax
	}
}
