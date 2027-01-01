package gamedata

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata/catalog"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/nuverserestore"
)

// ErrNoRow is returned when (user_id, server) has no row at all.
//
// It is NOT the same condition as "the response would be empty". The public
// faces 404 when every REQUESTED key is absent, which a present row can satisfy;
// the private face 404s only when the row itself is missing. Keeping the two
// apart is the whole reason this is a distinct error rather than a nil result.
var ErrNoRow = errors.New("gamedata: no row")

// Store reads and writes one game-data table.
type Store struct {
	restorer *nuverserestore.MysekaiRestorer
	pool     *Pool
	cat      *catalog.Catalog
	// maxCompactColumns bounds expanding a stored value; see Limits.
	maxCompactColumns int
}

// NewStore binds a pool to a pinned catalog.
func NewStore(p *Pool, c *catalog.Catalog) *Store { return &Store{pool: p, cat: c} }

// Catalog exposes the pinned catalog this store serves.
func (s *Store) Catalog() *catalog.Catalog { return s.cat }

// Row is one game-data row held as RAW COLUMN BYTES.
//
// Ordinary values pass through unchanged; compact values are expanded lazily.
// A Row belongs to one request and must not be mutated or used concurrently.
// Derived bytes are reused between the presence check and response rendering.
type Row struct {
	// ctx is the one of the read: values are expanded while the response is
	// rendered, and that has to end with the request.
	ctx               context.Context
	maxCompactColumns int

	restorer   *nuverserestore.MysekaiRestorer
	UserID     int64
	Server     string
	UploadTime int64
	HasUpload  bool

	cat *catalog.Catalog
	// byColumn holds the raw json bytes of every column that was selected and
	// was not NULL, keyed by column name.
	byColumn map[string][]byte
	// extra is the raw `extra` column, or nil.
	extra []byte
	// extraMembers is parsed lazily from extra on first use.
	extraMembers map[string]jsontext.Value
	extraParsed  bool
	// withoutPayments: see WithoutPayments.
	withoutPayments bool
	// expanded is keyed by canonical column, so compact aliases share work.
	expanded      map[string]rowValue
	parent        *rowValue
	expandedBytes int
}

type rowValue struct {
	raw []byte
	ok  bool
	err error
}

// Fetch reads one row. keys selects which data columns to read; nil or empty
// reads every column plus `extra`.
//
// Column identifiers in the generated SQL come only from the compiled catalog.
// A requested key that names no column contributes nothing to the statement.
func (s *Store) Fetch(ctx context.Context, userID int64, server string, keys []string) (*Row, error) {
	if s == nil || s.pool == nil {
		return nil, fmt.Errorf("gamedata: nil store")
	}
	code, ok := catalog.ServerCode(server)
	if !ok {
		if server != "" {
			// An unknown region can never have a row; treat it as absent rather
			// than as an error so the faces render their usual 404.
			return nil, ErrNoRow
		}
		// The empty region addresses the parked rows written for documents that
		// carry no `server` field. No serving route can produce it — they all
		// validate the region first — so this is reachable only from tooling.
		code = catalog.ServerUnknown
	}

	cols, entries := s.selectFor(keys)
	return s.fetchSelected(ctx, s.pool.QueryRow, userID, server, code, cols, entries)
}

// FetchWithout reads one row with every column except those serving the
// omitted keys, plus `extra`. It is the read behind a server-defined private
// profile: the omitted columns are the large ones the profile never serves, so
// not selecting them saves their detoast and transfer, not just their render.
func (s *Store) FetchWithout(ctx context.Context, userID int64, server string, omit []string) (*Row, error) {
	if s == nil || s.pool == nil {
		return nil, fmt.Errorf("gamedata: nil store")
	}
	code, ok := catalog.ServerCode(server)
	if !ok {
		// Every caller validated the region; an unknown one has no row.
		return nil, ErrNoRow
	}
	cols, entries := s.selectWithout(omit)
	return s.fetchSelected(ctx, s.pool.QueryRow, userID, server, code, cols, entries)
}

// selectWithout returns every data column except those the omitted keys
// resolve to, then `extra`, in pinned catalog order so one omit list always
// produces one prepared statement.
func (s *Store) selectWithout(omit []string) (quoted []string, plain []string) {
	skip := make(map[string]bool, len(omit))
	for _, k := range omit {
		if e, place := s.cat.Resolve(k); place == catalog.PlaceColumn {
			skip[e.Column] = true
		}
	}
	quoted = make([]string, 0, len(s.cat.Entries)+1)
	plain = make([]string, 0, len(s.cat.Entries)+1)
	for i := range s.cat.Entries {
		col := s.cat.Entries[i].Column
		if skip[col] {
			continue
		}
		quoted = append(quoted, catalog.QuoteIdent(col))
		plain = append(plain, col)
	}
	quoted = append(quoted, catalog.QuoteIdent(catalog.ExtraColumn))
	plain = append(plain, catalog.ExtraColumn)
	return quoted, plain
}

// fetchSelected runs the row read for an already-resolved column list.
func (s *Store) fetchSelected(ctx context.Context, queryRow func(context.Context, string, ...any) pgx.Row, userID int64, server string, code int16, cols, entries []string) (*Row, error) {
	guarded := make([]string, len(cols))
	for i, col := range cols {
		guarded[i] = "CASE WHEN NOT oversized THEN " + col + " END"
	}
	sql := fmt.Sprintf(
		`WITH measured AS MATERIALIZED (SELECT %s, %s, (%s) > $3 AS oversized FROM %s WHERE %s = $1 AND %s = $2)
		SELECT %s, oversized, %s FROM measured`,
		catalog.QuoteIdent(catalog.ColUploadTime),
		strings.Join(cols, ", "),
		storedJSONBytesSQL(cols),
		catalog.QuoteIdent(s.cat.Table),
		catalog.QuoteIdent(catalog.ColUserID),
		catalog.QuoteIdent(catalog.ColServer),
		catalog.QuoteIdent(catalog.ColUploadTime),
		strings.Join(guarded, ", "),
	)

	dest := make([]any, len(cols)+2)
	var uploadTime *int64
	var oversized bool
	dest[0] = &uploadTime
	dest[1] = &oversized
	raw := make([][]byte, len(cols))
	for i := range raw {
		dest[i+2] = &raw[i]
	}

	if err := queryRow(ctx, sql, userID, code, int64(DefaultLimits().MaxRowBytes)).Scan(dest...); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNoRow
		}
		return nil, fmt.Errorf("gamedata: read %s: %w", s.cat.Table, err)
	}
	if oversized {
		return nil, ErrPublishedResponseTooLarge
	}

	row := &Row{
		ctx:               ctx,
		maxCompactColumns: s.maxCompactColumns,

		UserID:   userID,
		restorer: s.restorer,
		Server:   server,
		cat:      s.cat,
		byColumn: make(map[string][]byte, len(cols)),
	}
	if uploadTime != nil {
		row.UploadTime, row.HasUpload = *uploadTime, true
	}
	for i, col := range cols {
		if raw[i] == nil {
			continue
		}
		if col == catalog.QuoteIdent(catalog.ExtraColumn) {
			row.extra = raw[i]
			continue
		}
		row.byColumn[entries[i]] = raw[i]
	}
	return row, nil
}

func storedJSONBytesSQL(quotedColumns []string) string {
	sizes := make([]string, len(quotedColumns))
	for i, col := range quotedColumns {
		sizes[i] = "COALESCE(octet_length(" + col + "::text),0)::bigint"
	}
	return strings.Join(sizes, " + ")
}

// selectFor returns the quoted column list and, positionally, the plain column
// name each element refers to.
func (s *Store) selectFor(keys []string) (quoted []string, plain []string) {
	if len(keys) == 0 {
		cols := s.cat.SelectColumns() // upload_time first, then data, then extra
		// Drop the leading upload_time: Fetch selects it explicitly.
		cols = cols[1:]
		plain = make([]string, 0, len(cols))
		for i := range s.cat.Entries {
			plain = append(plain, s.cat.Entries[i].Column)
		}
		plain = append(plain, catalog.ExtraColumn)
		return cols, plain
	}

	seen := make(map[string]bool, len(keys))
	for _, k := range keys {
		e, place := s.cat.Resolve(k)
		switch place {
		case catalog.PlaceColumn:
			if seen[e.Column] {
				continue
			}
			seen[e.Column] = true
			quoted = append(quoted, catalog.QuoteIdent(e.Column))
			plain = append(plain, e.Column)
		case catalog.PlaceUnknown:
			// Served out of `extra`; select it once.
			if !seen[catalog.ExtraColumn] {
				seen[catalog.ExtraColumn] = true
				quoted = append(quoted, catalog.QuoteIdent(catalog.ExtraColumn))
				plain = append(plain, catalog.ExtraColumn)
			}
		case catalog.PlaceMetadata:
			// upload_time is always selected; _id and server are the lookup key.
		case catalog.PlaceFlattenParent:
			// The parent owns no column: reading it means reading every child,
			// plus `extra` for the children this build does not name.
			for _, child := range s.cat.FlattenChildren() {
				if seen[child.Column] {
					continue
				}
				seen[child.Column] = true
				quoted = append(quoted, catalog.QuoteIdent(child.Column))
				plain = append(plain, child.Column)
			}
			if !seen[catalog.ExtraColumn] {
				seen[catalog.ExtraColumn] = true
				quoted = append(quoted, catalog.QuoteIdent(catalog.ExtraColumn))
				plain = append(plain, catalog.ExtraColumn)
			}
		}
	}
	if len(quoted) == 0 {
		// Every requested key was metadata. Select `extra` so the statement has
		// a column list at all; it costs one NULL read.
		quoted = append(quoted, catalog.QuoteIdent(catalog.ExtraColumn))
		plain = append(plain, catalog.ExtraColumn)
	}
	// Request order controls response order, but must not create different
	// prepared statements for the same set of selected columns.
	slices.Sort(plain)
	for i, col := range plain {
		quoted[i] = catalog.QuoteIdent(col)
	}
	return quoted, plain
}

// RawValue returns the raw JSON bytes for a requested key, expanding a compact
// value on the way out. ok=false means the key has no value in this row.
// The returned bytes belong to the Row and must not be modified.
func (r *Row) RawValue(key string) (raw []byte, ok bool, err error) {
	if r == nil {
		return nil, false, nil
	}
	e, place := r.cat.Resolve(key)
	switch place {
	case catalog.PlaceMetadata:
		return r.metadataValue(key)
	case catalog.PlaceColumn:
		return r.columnValue(e)
	case catalog.PlaceFlattenParent:
		// The flattened parent owns no column of its own; it is rebuilt from its
		// children. Falling through to `extra` here would answer 404 for the
		// single largest key in a mysekai document — updatedResources is 97.9%
		// of one, and `?key=updatedResources` is the main mysekai query.
		if r.parent == nil {
			raw, ok, err := r.flattenParent()
			r.parent = &rowValue{raw: raw, ok: ok, err: err}
		}
		return r.parent.raw, r.parent.ok, r.parent.err
	default:
		v, present := r.extraMember(key)
		return v, present, nil
	}
}

func (r *Row) columnValue(e *catalog.Entry) ([]byte, bool, error) {
	v, present := r.byColumn[e.Column]
	if !present {
		return nil, false, nil
	}
	restoreHarvest := (e.Key == nuverserestore.HarvestMaps || e.Child == nuverserestore.HarvestMaps) && r.restorer.Fingerprint(r.Server) != ""
	if !restoreHarvest && (e.Storage != catalog.StorageCompactJSON || !IsCompactValue(v)) {
		return v, true, nil
	}
	if cached, ok := r.expanded[e.Column]; ok {
		return cached.raw, cached.ok, cached.err
	}
	remaining := min(DefaultLimits().MaxKeyBytes, maxPrivateResponseBytes-r.expandedBytes)
	var raw []byte
	var err error
	if restoreHarvest {
		raw, err = r.restorer.JSONWithLimit(r.Server, v, remaining)
		_, tooManyRows := errors.AsType[*nuverserestore.RowLimitError](err)
		if tooManyRows || errors.Is(err, nuverserestore.ErrRestoredJSONTooLarge) {
			err = ErrPublishedResponseTooLarge
		}
	} else {
		ctx := r.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		raw, err = expandCompactJSONWithLimit(ctx, v, remaining, r.maxCompactColumns)
	}
	if err != nil {
		raw = nil
	}
	r.expandedBytes += len(raw)
	if r.expanded == nil {
		r.expanded = make(map[string]rowValue)
	}
	r.expanded[e.Column] = rowValue{raw: raw, ok: err == nil, err: err}
	return raw, err == nil, err
}

// flattenParent rebuilds the flattened sub-document from its per-child columns,
// re-nesting any unknown children parked under the same name inside `extra`.
func (r *Row) flattenParent() ([]byte, bool, error) {
	out := make([]byte, 0, 4096)
	out = append(out, '{')
	first := true
	any := false

	for _, child := range r.cat.FlattenChildren() {
		v, present, err := r.columnValue(child)
		if err != nil {
			return nil, false, err
		}
		if !present {
			continue
		}
		out, err = appendBoundedMember(out, &first, child.Child, v, maxPrivateResponseBytes)
		if err != nil {
			return nil, false, err
		}
		any = true
	}

	for k, v := range r.extraFlattened() {
		var err error
		out, err = appendBoundedMember(out, &first, k, v, maxPrivateResponseBytes)
		if err != nil {
			return nil, false, err
		}
		any = true
	}

	if !any {
		return nil, false, nil
	}
	return append(out, '}'), true, nil
}

// extraFlattened returns the children of the flattened parent that the catalog
// does not name, as a response may serve them.
func (r *Row) extraFlattened() map[string]jsontext.Value {
	if r.cat.FlattenKey == "" {
		return nil
	}
	parked, ok := r.extraMember(r.cat.FlattenKey)
	if !ok {
		return nil
	}
	var children map[string]jsontext.Value
	if err := json.Unmarshal(parked, &children); err != nil {
		return nil
	}
	if raw, ok := children[userGamedataKey]; ok {
		// Like the one at the top level. What is no object has none of its fields.
		if filtered, err := filterUserGamedata(raw, true); err == nil {
			children[userGamedataKey] = filtered
		} else {
			delete(children, userGamedataKey)
		}
	}
	if r.withoutPayments {
		for _, key := range paymentKeys {
			delete(children, key)
		}
	}
	return children
}

// paymentKeys is what a document tells about payments, in both spellings.
var paymentKeys = []string{
	"userBillingRefunds", catalog.CompactFieldName("userBillingRefunds"),
	"userUnprocessedOrders", catalog.CompactFieldName("userUnprocessedOrders"),
}

// WithoutPayments takes the payment keys out of the row, at the top level and in
// the flattened parent, for an answer to others than the owner. No selection of
// keys brings them back. Call it before anything of the row is asked for.
func (r *Row) WithoutPayments() {
	r.withoutPayments = true
	r.extraMember("") // parses extraMembers
	for _, key := range paymentKeys {
		delete(r.extraMembers, key)
		for _, name := range []string{key, r.cat.FlattenKey + "." + key} {
			if e, place := r.cat.Resolve(name); place == catalog.PlaceColumn {
				delete(r.byColumn, e.Column)
			}
		}
	}
}

func (r *Row) metadataValue(key string) ([]byte, bool, error) {
	switch key {
	case catalog.ColUploadTime:
		if !r.HasUpload {
			return nil, false, nil
		}
		return []byte(fmt.Sprintf("%d", r.UploadTime)), true, nil
	case "_id":
		return []byte(fmt.Sprintf("%d", r.UserID)), true, nil
	case catalog.ColServer:
		b, err := json.Marshal(r.Server)
		return b, err == nil, err
	}
	return nil, false, nil
}

func (r *Row) extraMember(key string) ([]byte, bool) {
	if !r.extraParsed {
		r.extraParsed = true
		if len(r.extra) > 0 {
			var m map[string]jsontext.Value
			if err := json.Unmarshal(r.extra, &m); err == nil {
				r.extraMembers = m
			}
		}
	}
	v, ok := r.extraMembers[key]
	if !ok {
		return nil, false
	}
	return v, true
}

// HasAny reports whether at least one of keys has a value in this row.
//
// This is the 404 test for the public faces: MongoDB's inclusion projection
// returned an EMPTY document when none of the requested keys existed, and the
// handler turned that into 404. A naive port answers 200 with a body full of
// `[]` instead, because in PostgreSQL the row exists regardless.
//
// A value that is too large to serve, or that the request ran out of time for,
// is there all the same: rendering it reports why it is not served.
func (r *Row) HasAny(keys []string) bool {
	for _, k := range keys {
		_, ok, err := r.RawValue(k)
		if (ok && err == nil) || errors.Is(err, ErrPublishedResponseTooLarge) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return true
		}
	}
	return false
}

// Keys returns every catalog key that has a value in this row, in catalog order,
// followed by the members of `extra` in stored order.
func (r *Row) Keys() []string {
	out := make([]string, 0, len(r.byColumn)+4)
	for i := range r.cat.Entries {
		e := &r.cat.Entries[i]
		if _, ok := r.byColumn[e.Column]; ok {
			out = append(out, e.Key)
		}
	}
	return out
}

// ExtraKeys returns the member names of the `extra` column.
func (r *Row) ExtraKeys() []string {
	r.extraMember("") // force parse
	if len(r.extraMembers) == 0 {
		return nil
	}
	out := make([]string, 0, len(r.extraMembers))
	for k := range r.extraMembers {
		out = append(out, k)
	}
	return out
}

// UploadTime reads just the generation stamp for one row.
//
// It is a separate, narrow query rather than a Fetch: the stamp is consulted on
// every conditional request and on the cache write fence, and pulling a whole
// wide row to read one bigint would make the 304 path more expensive than the
// response it avoids.
//
// found=false means the row exists but carries no upload_time, or there is no
// row at all — both of which the caller treats as "no usable generation".
func (s *Store) UploadTime(ctx context.Context, userID int64, server string) (stamp int64, found bool, err error) {
	if s == nil || s.pool == nil {
		return 0, false, fmt.Errorf("gamedata: nil store")
	}
	code, ok := catalog.ServerCode(server)
	if !ok {
		return 0, false, nil
	}
	sql := fmt.Sprintf(`SELECT %s FROM %s WHERE %s = $1 AND %s = $2`,
		catalog.QuoteIdent(catalog.ColUploadTime),
		catalog.QuoteIdent(s.cat.Table),
		catalog.QuoteIdent(catalog.ColUserID),
		catalog.QuoteIdent(catalog.ColServer))

	var v *int64
	if err := s.pool.QueryRow(ctx, sql, userID, code).Scan(&v); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("gamedata: read upload_time: %w", err)
	}
	if v == nil {
		return 0, false, nil
	}
	return *v, true, nil
}

// ExtraValue returns a member of the `extra` column by name, without consulting
// the catalog.
//
// It exists for the one case where a key legitimately lives in `extra` even
// though it DOES resolve to a column: when a document carries both spellings of
// a compact key, the row form takes the column and the compact form is parked
// here. RawValue would answer with the column for that key, which is the right
// answer for serving and the wrong one for auditing.
func (r *Row) ExtraValue(key string) ([]byte, bool) {
	if r == nil {
		return nil, false
	}
	return r.extraMember(key)
}
