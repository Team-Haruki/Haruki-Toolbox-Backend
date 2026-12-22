package msgpackcodec

import "fmt"

// Limits bound what one untrusted document may decode into. The size of the
// payload says little about it: an empty map is one byte on the wire and a
// one-entry map three, but they take 64 and about 340 bytes decoded, so 2 MiB
// became 235 MiB of live heap. Running out of memory cannot be recovered from,
// so the limits are checked before the decoder runs.
//
// A field that is not positive takes its default.
type Limits struct {
	// MaxValues caps everything that is decoded: map keys, nil and empty
	// containers count too, because each takes at least one slot.
	MaxValues int
	// MaxMaps caps the maps, by far the most expensive values.
	MaxMaps int
}

// DefaultLimits leaves a wide margin over real documents. The largest JP suite
// is about 24 MB as JSON, which is some 130,000 maps and cannot be much over
// 350,000 even if every map in it were one of the smallest the game sends.
func DefaultLimits() Limits {
	return Limits{MaxValues: 10_000_000, MaxMaps: 1_000_000}
}

// OrDefault fills in the default of every field that is not positive.
func (l Limits) OrDefault() Limits {
	defaults := DefaultLimits()
	if l.MaxValues <= 0 {
		l.MaxValues = defaults.MaxValues
	}
	if l.MaxMaps <= 0 {
		l.MaxMaps = defaults.MaxMaps
	}
	return l
}

// Size is what a document would decode into.
type Size struct {
	Bytes, Values, Maps int
}

// LimitError reports a well-formed document over the limits. It holds counts
// only, never content, and is safe to log.
type LimitError struct {
	Size   Size
	Limits Limits
}

func (e *LimitError) Error() string {
	return fmt.Sprintf("document of %d bytes holds %d values and %d maps, over the limit of %d values or %d maps",
		e.Size.Bytes, e.Size.Values, e.Size.Maps, e.Limits.MaxValues, e.Limits.MaxMaps)
}
