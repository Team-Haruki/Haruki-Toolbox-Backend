package gamedata

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsonvalue"
)

// Limits bound how much an upload may store.
//
// These exist because removing MongoDB removes the only upper bound the system
// had on attacker-influenced growth. Mongo refuses a document over 16 MB;
// PostgreSQL accepts 1 GB in a single field and an upload may be 64 MiB, so
// without explicit caps a single upload could store two orders of magnitude more
// than anything the game produces.
//
// Upload payloads are decrypted with the PUBLIC Project Sekai client key, so
// their contents and their key names are attacker-influenced, not merely
// user-supplied.
type Limits struct {
	// MaxKeyBytes caps one key's encoded value. Production's largest observed
	// single key is ~6.5 MB (userCostume3dStatuses, a whole-game catalogue).
	MaxKeyBytes int
	// MaxRowBytes caps the whole upload. Production's largest observed document
	// is 13.52 MB with 21 keys blanked, and ~24 MB with them restored.
	MaxRowBytes int
	// MaxExtraKeys caps how many unknown top-level keys one upload may park in
	// `extra`. A legitimate client sends keys this build does not know only when
	// the game ships new ones — a handful at a time, not thousands.
	MaxExtraKeys int
	// MaxExtraBytes caps the encoded size of the whole `extra` column.
	MaxExtraBytes int
	// MaxCompactColumns caps the columns of one compact value. The game's
	// widest has ten. Unlike the others, a value that is not positive
	// means the default: expanding is never unbounded.
	MaxCompactColumns int
}

// DefaultLimits are sized from the measured production distribution with room
// for the game to grow, not from what PostgreSQL happens to tolerate.
func DefaultLimits() Limits {
	return Limits{
		MaxKeyBytes:   64 << 20,  // 64 MiB: ~10x the largest observed key
		MaxRowBytes:   192 << 20, // 192 MiB: ~8x the largest observed document
		MaxExtraKeys:  128,
		MaxExtraBytes: 32 << 20,

		MaxCompactColumns: 1024,
	}
}

// ColumnLimitError refuses to expand a compact value with too many columns. It
// holds counts only. To a reader it is one more response over the size limit.
type ColumnLimitError struct {
	Columns, Limit int
}

func (e *ColumnLimitError) Error() string {
	return fmt.Sprintf("gamedata: compact value has %d columns, over the limit of %d", e.Columns, e.Limit)
}

func (*ColumnLimitError) Unwrap() error { return ErrPublishedResponseTooLarge }

// ValidateUploadFieldNames rejects field names an upload must never carry.
//
// It keeps the MongoDB-era rejection of `.` and `$` even though PostgreSQL has
// no such operators: those names round-tripped through the Mongo path during
// the cutover, and a name that is legal in one store and an operator in the other is
// exactly the kind of difference that turns into an injection later.
//
// It additionally rejects NUL and invalid UTF-8, which MongoDB accepted:
//   - `jsonb` refuses NUL outright, so a stored NUL would become a hard write
//     error the day any column changed type;
//   - invalid UTF-8 cannot be represented in a json column and would be
//     rejected by the server mid-transaction rather than at the edge.
func ValidateUploadFieldNames(value any) error {
	_, err := validateNames(value, 0)
	return err
}

// validateUpload is ValidateUploadFieldNames for a whole upload. It returns an
// upper bound of what each key takes as JSON, name included.
func validateUpload(data map[string]any) (map[string]int, error) {
	bounds := make(map[string]int, len(data))
	for key, value := range data {
		if err := validateFieldName(key); err != nil {
			return nil, err
		}
		bound, err := validateNames(value, 1)
		if err != nil {
			return nil, err
		}
		bounds[key] = textJSONBytes*len(key) + groupJSONBytes + bound
	}
	return bounds, nil
}

const maxValidateDepth = 256

// validateNames checks value and returns an upper bound of its size as JSON.
// The walk is there anyway, and the bound spares nearly every upload another one.
func validateNames(value any, depth int) (bound int, err error) {
	if depth > maxValidateDepth {
		return 0, fmt.Errorf("gamedata: upload nesting deeper than %d", maxValidateDepth)
	}
	switch v := value.(type) {
	case map[string]any:
		bound = groupJSONBytes
		for k, val := range v {
			if err := validateFieldName(k); err != nil {
				return 0, err
			}
			n, err := validateNames(val, depth+1)
			if err != nil {
				return 0, err
			}
			bound += textJSONBytes*len(k) + groupJSONBytes + n
		}
		return bound, nil
	case []any:
		bound = groupJSONBytes
		for _, item := range v {
			n, err := validateNames(item, depth+1)
			if err != nil {
				return 0, err
			}
			bound += n
		}
		return bound, nil
	case string:
		if !utf8.ValidString(v) {
			return 0, fmt.Errorf("gamedata: invalid UTF-8 in a string value")
		}
		if strings.ContainsRune(v, 0) {
			return 0, fmt.Errorf("gamedata: NUL in a string value")
		}
		return textJSONBytes*len(v) + groupJSONBytes, nil
	case []byte:
		return (len(v)+2)/3*4 + groupJSONBytes, nil
	case jsonvalue.Number:
		return len(v) + groupJSONBytes, nil
	case nil, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return scalarJSONBytes, nil
	default:
		return unboundedJSONBytes, nil
	}
}

func validateFieldName(k string) error {
	if strings.ContainsAny(k, ".$") {
		return fmt.Errorf("gamedata: invalid field name %q", k)
	}
	if strings.ContainsRune(k, 0) {
		return fmt.Errorf("gamedata: NUL in field name")
	}
	if !utf8.ValidString(k) {
		return fmt.Errorf("gamedata: invalid UTF-8 in field name")
	}
	return nil
}

// checkLimits enforces Limits over the encoded columns of one upload.
func checkLimits(l Limits, perKey map[string]int, extraKeys, extraBytes, total int) error {
	if l.MaxKeyBytes > 0 {
		for k, n := range perKey {
			if n > l.MaxKeyBytes {
				return fmt.Errorf("gamedata: key %q is %d bytes, over the %d byte limit", k, n, l.MaxKeyBytes)
			}
		}
	}
	if l.MaxExtraKeys > 0 && extraKeys > l.MaxExtraKeys {
		return fmt.Errorf("gamedata: upload carries %d unknown top-level keys, over the %d limit",
			extraKeys, l.MaxExtraKeys)
	}
	if l.MaxExtraBytes > 0 && extraBytes > l.MaxExtraBytes {
		return fmt.Errorf("gamedata: unknown keys total %d bytes, over the %d byte limit",
			extraBytes, l.MaxExtraBytes)
	}
	if l.MaxRowBytes > 0 && total > l.MaxRowBytes {
		return fmt.Errorf("gamedata: upload totals %d bytes, over the %d byte limit", total, l.MaxRowBytes)
	}
	return nil
}
