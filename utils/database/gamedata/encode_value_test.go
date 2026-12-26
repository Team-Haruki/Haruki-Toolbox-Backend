package gamedata

import (
	json "encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsonvalue"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata/catalog"
)

// allocated returns what fn allocates, in bytes.
func allocated(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// allocatedAtLeast is allocated for what takes its buffers from a pool. A
// garbage collection empties the pool, and the race detector drops buffers at
// random, so only the best of several runs tells what fn itself needs. It ends
// with the first run that needs no more than most.
func allocatedAtLeast(most uint64, fn func()) uint64 {
	least := allocated(fn)
	for i := 1; i < 20 && least > most; i++ {
		least = min(least, allocated(fn))
	}
	return least
}

// ★ An upload over a limit is refused before it is written out: a control
// character takes six bytes as JSON, so the text of a small upload can be over
// every limit.
func TestTextOverALimitIsNotWrittenOut(t *testing.T) {
	const size = 1 << 20
	text := strings.Repeat("\x01", size)
	parts := func(n int) map[string]any {
		out := map[string]any{}
		for i := range n {
			out[fmt.Sprintf("part%d", i)] = strings.Repeat("\x01", size/n)
		}
		return out
	}
	limits := Limits{MaxKeyBytes: 3 * size, MaxExtraBytes: 3 * size, MaxRowBytes: 5 * size}
	for name, tc := range map[string]struct {
		store *Store
		mode  WriteMode
		data  map[string]any
		most  uint64 // what may be allocated on the way
	}{
		"known key":                 {suiteStore(), WriteSuite, map[string]any{"userCards": text}, size / 2},
		"known key, sorted":         {suiteStore(), WriteSuite, map[string]any{"userCostume3dStatuses": text}, size / 2},
		"unknown key":               {suiteStore(), WriteSuite, map[string]any{"noSuchKey": text}, size / 2},
		"a name":                    {suiteStore(), WriteSuite, map[string]any{"userCards": map[string]any{text: 1}}, size / 2},
		"binary":                    {suiteStore(), WriteSuite, map[string]any{"userCards": make([]byte, 4*size)}, size / 2},
		"in many parts":             {suiteStore(), WriteSuite, map[string]any{"userCards": parts(64)}, size / 2},
		"known child":               {mysekaiStore(), WriteMysekai, map[string]any{"updatedResources": map[string]any{"userMysekaiMaterials": text}}, size / 2},
		"unknown child":             {mysekaiStore(), WriteMysekai, map[string]any{"updatedResources": map[string]any{"noSuchKey": text}}, size / 2},
		"parent that is no object":  {mysekaiStore(), WriteMysekai, map[string]any{"updatedResources": text}, size / 2},
		"several keys, one upload":  {suiteStore(), WriteSuite, map[string]any{"userCards": text[:size/3], "userDecks": text[:size/3], "userAreas": text[:size/3]}, 16 * size},
		"numbers, no text to count": {suiteStore(), WriteSuite, map[string]any{"userCards": slicesRepeat(any(math.MaxUint64/3), size/5)}, 24 * size},
	} {
		t.Run(name, func(t *testing.T) {
			var err error
			took := allocatedAtLeast(tc.most, func() { _, err = tc.store.EncodeOnly(tc.data, tc.mode, limits) })
			if !errors.Is(err, errValueTooLarge) {
				t.Fatalf("err = %v", err)
			}
			if len(err.Error()) > 300 {
				t.Fatalf("the error holds content: %d bytes", len(err.Error()))
			}
			if took > tc.most {
				t.Fatalf("allocated %d KiB for an upload that is refused, at most %d", took>>10, tc.most>>10)
			}
		})
	}
}

func slicesRepeat(v any, n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = v
	}
	return out
}

// randomValue is a value as an upload can hold it, with every kind of text.
func randomValue(r *rand.Rand, depth int) any {
	texts := []string{"", "a", "possession", "\x01\x02", "say \"hi\"\\", "ミク\n", strings.Repeat("\x1f", 40), strings.Repeat("z", 60)}
	numbers := []any{nil, true, int64(-1), int8(3), uint64(math.MaxUint64), 1.5, -math.MaxFloat64, float32(0.1), jsonvalue.Number("-12.50")}
	switch kind := r.IntN(8); {
	case kind < 2 && depth < 4:
		out := map[string]any{}
		for range r.IntN(5) {
			out[strings.ReplaceAll(texts[r.IntN(len(texts))], ".", "")+fmt.Sprint(r.IntN(9))] = randomValue(r, depth+1)
		}
		return out
	case kind < 4 && depth < 4:
		out := make([]any, r.IntN(5))
		for i := range out {
			out[i] = randomValue(r, depth+1)
		}
		return out
	case kind == 4:
		return []byte(texts[r.IntN(len(texts))])
	case kind == 5:
		return numbers[r.IntN(len(numbers))]
	default:
		return texts[r.IntN(len(texts))]
	}
}

func decodeAll(t *testing.T, b []byte) (v any) {
	t.Helper()
	if b == nil {
		return nil
	}
	if err := json.Unmarshal(b, &v, jsonvalue.Numbers); err != nil {
		t.Fatalf("%v in %s", err, b)
	}
	return v
}

// ★ Stopping on the way refuses exactly the uploads that are over a limit once
// they are written out, and stores the same as without limits.
func TestLimitsOnTheWayDecideLikeAfterwards(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	suiteKeys := []string{"userCards", "userCostume3dStatuses", "userDecks", "userAreas", "noSuchKey", "another\x01One", "userEvents", "userMusicResults", "compactUserMusicResults"}
	children := []string{"userMysekaiMaterials", "userMysekaiHarvestMaps", "noSuchChild", "other\x02Child", "userBirthdayParties"}
	accepted, refused := 0, 0
	for range 6000 {
		data, store, mode := map[string]any{"upload_time": int64(1)}, suiteStore(), WriteSuite
		if r.IntN(3) == 0 {
			store, mode = mysekaiStore(), WriteMysekai
			sub := map[string]any{}
			for range r.IntN(4) {
				sub[children[r.IntN(len(children))]] = randomValue(r, 0)
			}
			data["updatedResources"] = sub
			if r.IntN(8) == 0 {
				data["updatedResources"] = randomValue(r, 3)
			}
		}
		for range r.IntN(6) {
			data[suiteKeys[r.IntN(len(suiteKeys))]] = randomValue(r, 0)
		}
		bounds, err := validateUpload(data)
		if err != nil {
			t.Fatal(err)
		}
		var allStats, stats WriteStats
		all, err := store.encode(data, bounds, mode, &allStats, Limits{})
		if err != nil {
			t.Fatal(err)
		}
		limit := func() int { return r.IntN(2) * (1 + r.IntN(300)) }
		limits := Limits{MaxKeyBytes: limit(), MaxExtraBytes: limit(), MaxRowBytes: 2 * limit(), MaxExtraKeys: r.IntN(4)}
		after := checkLimits(limits, all.perKeyBytes, len(allStats.ExtraKeys), all.extraBytes, allStats.Bytes)
		enc, err := store.encode(data, bounds, mode, &stats, limits)
		if err == nil {
			err = checkLimits(limits, enc.perKeyBytes, len(stats.ExtraKeys), enc.extraBytes, stats.Bytes)
		}
		if (err == nil) != (after == nil) {
			t.Fatalf("on the way: %v\nafterwards: %v\nlimits %+v\nupload %q", err, after, limits, data)
		}
		if err != nil {
			refused++
			continue
		}
		accepted++
		if len(enc.columns) != len(all.columns) || stats.Bytes != allStats.Bytes || !reflect.DeepEqual(decodeAll(t, enc.extra), decodeAll(t, all.extra)) {
			t.Fatalf("the result depends on the limits: %+v, %+v", stats, allStats)
		}
		for column, b := range enc.columns {
			if !reflect.DeepEqual(decodeAll(t, b), decodeAll(t, all.columns[column])) {
				t.Fatalf("%s = %s, without limits %s", column, b, all.columns[column])
			}
		}
	}
	if accepted < 1000 || refused < 1000 {
		t.Fatalf("%d accepted and %d refused: one side is hardly tested", accepted, refused)
	}
}

// The bound decides whether an upload is watched while it is encoded, so it may
// never be too small. For the text of real uploads it must not be so large that
// they are all watched.
func TestTheBoundIsOverTheSize(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 6))
	for range 5000 {
		v := randomValue(r, 0)
		bound, err := validateNames(v, 0)
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if text := textBytes(v, math.MaxInt); len(b) >= bound || text > len(b) {
			t.Fatalf("%q takes %d bytes, bound %d, text %d", v, len(b), bound, text)
		}
	}
	if bound, err := validateNames(struct{ X int }{1}, 0); err != nil || bound < unboundedJSONBytes {
		t.Fatalf("bound of an unknown type = %d, %v", bound, err)
	}
	records := slicesRepeat(map[string]any{"userId": int64(7486493092749597481), "costume3dId": int64(12345), "status": "no_possession", "obtainedAt": int64(1766600000000)}, 62_000)
	b, _ := json.Marshal(records)
	bound, _ := validateNames(records, 0)
	if limit := DefaultLimits().MaxKeyBytes; len(b) < 6<<20 || bound > limit {
		t.Fatalf("a value like the largest real one, %d bytes, has the bound %d, over the limit of %d", len(b), bound, limit)
	}
}

// What has no column is encoded once, not once per level.
func TestUnknownKeysAreEncodedOnce(t *testing.T) {
	const size = 4 << 20
	text := strings.Repeat("a", size)
	for name, data := range map[string]map[string]any{
		"top level": {"noSuchKey": text},
		"child":     {"updatedResources": map[string]any{"noSuchKey": text}},
	} {
		store := &Store{cat: catalog.Mysekai()}
		var err error
		const most = size + size/2 // the result, and nothing of its size next to it
		took := allocatedAtLeast(most, func() { _, err = store.EncodeOnly(data, WriteMysekai, DefaultLimits()) })
		if err != nil {
			t.Fatal(err)
		}
		if took > most {
			t.Errorf("%s: allocated %d KiB for %d KiB", name, took>>10, size>>10)
		}
	}
}
