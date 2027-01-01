package jsonvalue

import "encoding/binary"

// escapes holds what each byte of a text takes in JSON beyond itself, the way
// encoding/json/v2 writes it by default: quote, backslash and the control
// characters with a short form become two bytes, every other control character
// becomes six (\u0001).
var escapes = func() (extra [256]uint8) {
	for c := range 0x20 {
		extra[c] = 5
	}
	for _, c := range []byte{'\b', '\f', '\n', '\r', '\t', '"', '\\'} {
		extra[c] = 1
	}
	return extra
}()

// EscapeBytes returns how much longer text is as JSON than as it stands, without
// the quotes around it.
//
// It looks at eight bytes at a time, because hardly any text holds something to
// escape: the last eight may overlap with the ones before.
func EscapeBytes(text []byte) (extra int) {
	if len(text) < 8 {
		for _, c := range text {
			extra += int(escapes[c])
		}
		return extra
	}
	last := len(text) - 8
	for i := 0; i < last; i += 8 {
		if mayEscape(binary.LittleEndian.Uint64(text[i:])) {
			for _, c := range text[i : i+8] {
				extra += int(escapes[c])
			}
		}
	}
	if mayEscape(binary.LittleEndian.Uint64(text[last:])) {
		for _, c := range text[(last+7)/8*8:] {
			extra += int(escapes[c])
		}
	}
	return extra
}

// mayEscape reports whether one of the eight bytes in x is a quote, a backslash
// or a control character. It may say so without reason, but never misses one.
func mayEscape(x uint64) bool {
	const ones, high = 0x0101010101010101, 0x8080808080808080
	quote, backslash := x^(ones*'"'), x^(ones*'\\')
	return ((x-ones*0x20)&^x|(quote-ones)&^quote|(backslash-ones)&^backslash)&high != 0
}

// EscapeStringBytes is EscapeBytes for a string. It copies nothing larger than a
// small buffer.
func EscapeStringBytes(text string) (extra int) {
	var part [1024]byte
	for len(text) > 0 {
		n := copy(part[:], text)
		extra += EscapeBytes(part[:n])
		text = text[n:]
	}
	return extra
}
