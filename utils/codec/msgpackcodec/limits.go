package msgpackcodec

import "fmt"

// Limits bound what one untrusted document may decode into. The size of the
// payload says little about it, because small containers take far more room
// decoded than on the wire. Running out of memory cannot be recovered from, so
// the limits are checked before the decoder runs.
//
// A field that is not positive takes its default.
type Limits struct {
	// MaxValues caps everything that is decoded: map keys, nil and empty
	// containers count too, because each takes at least one slot.
	MaxValues int
	// MaxMaps caps the maps, by far the most expensive values.
	MaxMaps int
}

// DefaultLimits leaves room over real documents. The largest ones measured in
// production (December 2026) are JP suites of 15.5 MiB with 2.3 million values
// and 325,000 maps; the next region has 254,000 maps.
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
	// Memory estimates the live heap bytes of the decoded document, with its text
	// as long as it becomes when it is stored as JSON: a control character takes
	// one byte here and six there, and a document may consist of them. Restored
	// estimates what its arrays take on top if every one of them is a positional
	// row and becomes a map (package nuverserestore), so it is an upper bound.
	Memory, Restored int
}

// Heap bytes of the generic values. The estimate only has to be right enough to
// decide how many documents are decoded side by side.
const (
	scalarHeapBytes = 16 // a boxed number or string header; string data is in Size.Bytes
	sliceHeapBytes  = 24 // a boxed slice header
	slotHeapBytes   = 18 // one element of a []any, rounded up to a size class

	// maxRowColumns caps the map a row becomes, which is never wider than its
	// schema; the widest record of the game has 27 columns.
	maxRowColumns = 64
)

// mapHeapBytes estimates a map[string]any with room for n entries: groups of
// eight slots of 32 bytes, as many as a power of two, at most 7/8 full.
func mapHeapBytes(n int) int {
	switch {
	case n == 0:
		return 48
	case n <= 8:
		return 336
	}
	slots := 16
	for slots*7/8 < n {
		slots *= 2
	}
	return 112 + slots*36
}

// HeapBytes estimates the live heap bytes of a decoded document, or of a part of
// one, with the measures of Size.Memory, apart from text that grows as JSON.
func HeapBytes(value any) int {
	switch value := value.(type) {
	case map[string]any:
		total := mapHeapBytes(len(value))
		for key, element := range value {
			total += len(key) + HeapBytes(element)
		}
		return total
	case map[any]any:
		total := mapHeapBytes(len(value))
		for key, element := range value {
			total += HeapBytes(key) + HeapBytes(element)
		}
		return total
	case []any:
		total := sliceHeapBytes + slotHeapBytes*len(value)
		for _, element := range value {
			total += HeapBytes(element)
		}
		return total
	case string:
		return scalarHeapBytes + len(value)
	case []byte:
		return sliceHeapBytes + len(value)
	default:
		return scalarHeapBytes
	}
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
