package gamedata

import (
	json "encoding/json/v2"
	"errors"
	"fmt"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsonvalue"
)

// Upper bounds of a value as JSON, with the comma behind it.
const (
	scalarJSONBytes = 26 // the longest number is a float64 of 24 characters
	groupJSONBytes  = 3
	textJSONBytes   = 6 // per byte of text, if all of it has to be escaped

	// unboundedJSONBytes stands for a value of a type that does not come out of
	// a decoded upload. It is over every limit, and a document full of them does
	// not overflow.
	unboundedJSONBytes = 1 << 38
)

var errValueTooLarge = errors.New("gamedata: value over its byte limit")

// uploadEncoder renders the values of one upload within its limits. A value
// that passes one is given up on the way: text can take six times its size as
// JSON, so writing it out first would let a small upload take a lot of memory.
//
// Every value comes with an upper bound of its size, which validateUpload has
// computed next to its checks. An ordinary document is far below the limits by
// that bound already, and is encoded as directly as without limits.
type uploadEncoder struct {
	limits Limits
	// total is what the columns take so far.
	total int
}

// column renders the value of a key that has a column of its own.
func (e *uploadEncoder) column(key string, value any, bound int, opts ...json.Options) ([]byte, error) {
	b, err := e.encode(value, bound, e.limits.MaxKeyBytes, opts...)
	if errors.Is(err, errValueTooLarge) {
		return nil, fmt.Errorf("gamedata: key %q is over the limit of %d bytes, or the upload over the one of %d bytes: %w", key, e.limits.MaxKeyBytes, e.limits.MaxRowBytes, err)
	}
	return b, err
}

// extra renders the object of everything that has no column, in one go.
func (e *uploadEncoder) extra(members map[string]any, bound int) ([]byte, error) {
	b, err := e.encode(members, bound, e.limits.MaxExtraBytes)
	if errors.Is(err, errValueTooLarge) {
		return nil, fmt.Errorf("gamedata: unknown keys are over the limit of %d bytes, or the upload over the one of %d bytes: %w", e.limits.MaxExtraBytes, e.limits.MaxRowBytes, err)
	}
	return b, err
}

// encode renders value in at most limit bytes, and in what is left of the whole
// upload. A limit that is not positive does not count, as in checkLimits.
func (e *uploadEncoder) encode(value any, bound, limit int, opts ...json.Options) (b []byte, err error) {
	if left := e.limits.MaxRowBytes - e.total; e.limits.MaxRowBytes > 0 && (limit <= 0 || left < limit) {
		if left <= 0 {
			return nil, errValueTooLarge
		}
		limit = left
	}
	if limit <= 0 || bound <= limit {
		b, err = json.Marshal(value, opts...)
	} else {
		b, err = marshalWithin(value, limit, opts...)
	}
	if err != nil && !errors.Is(err, errValueTooLarge) {
		return nil, fmt.Errorf("gamedata: encode value: %w", err)
	}
	e.total += len(b)
	return b, err
}

// marshalWithin is json.Marshal for a value that may take more than limit
// bytes; it stops there. The encoder hands over what it has written in small
// parts, but a single text only when it is complete, so the text is counted
// before.
func marshalWithin(value any, limit int, opts ...json.Options) ([]byte, error) {
	if textBytes(value, limit) > limit {
		return nil, errValueTooLarge
	}
	w := boundedBuffer{limit: limit}
	if err := json.MarshalWrite(&w, value, opts...); err != nil {
		if w.full {
			return nil, errValueTooLarge
		}
		return nil, err
	}
	return w.b, nil
}

type boundedBuffer struct {
	b     []byte
	limit int
	full  bool
}

func (w *boundedBuffer) Write(p []byte) (int, error) {
	if len(p) > w.limit-len(w.b) {
		w.full = true
		return 0, errValueTooLarge
	}
	w.b = append(w.b, p...)
	return len(p), nil
}

// textBytes returns what the text in value takes as JSON, or a number over limit
// as soon as that is certain.
func textBytes(value any, limit int) (total int) {
	switch v := value.(type) {
	case string:
		if total = len(v) + 2; total <= limit {
			total += jsonvalue.EscapeStringBytes(v)
		}
	case []byte:
		total = (len(v)+2)/3*4 + 2
	case map[string]any:
		for key, element := range v {
			if total += textBytes(key, limit-total); total > limit {
				return total
			}
			if total += textBytes(element, limit-total); total > limit {
				return total
			}
		}
	case []any:
		for _, element := range v {
			if total += textBytes(element, limit-total); total > limit {
				return total
			}
		}
	}
	return total
}
