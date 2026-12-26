package upload

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/msgpackcodec"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/nuverserestore"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/sekai"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

const testCryptoKey = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

func limitedDataHandler(t *testing.T, limits msgpackcodec.Limits, log io.Writer) (*DataHandler, func(maps int) []byte) {
	t.Helper()
	material := utils.CryptoMaterial{Key: testCryptoKey, IV: "0102030405060708090a0b0c0d0e0f10"}
	cryptor := sekai.NewServerCryptor(sekai.ServerCryptorConfig{
		Regions:      map[string]utils.CryptoMaterial{"jp": material, "cn": material},
		DecodeLimits: limits,
	})
	h := &DataHandler{ServerCryptor: cryptor, Logger: harukiLogger.NewLogger("test", "INFO", log), DocumentBudget: NewDocumentBudget(0)}
	return h, func(maps int) []byte {
		rows := make([]any, maps-1)
		for i := range rows {
			rows[i] = map[string]any{}
		}
		raw, err := cryptor.Pack(map[string]any{"secretField": rows}, utils.SupportedDataUploadServerJP)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
}

// idle reports whether no document holds any of the budget or a turn.
func (b *DocumentBudget) idle() bool {
	if b.turns.Running() != 0 || !b.room.TryAcquire(b.total) {
		return false
	}
	b.room.Release(b.total)
	return true
}

func TestDecodeUploadRefusesAnOversizedDocumentAndLogsItsCounts(t *testing.T) {
	var log bytes.Buffer
	h, pack := limitedDataHandler(t, msgpackcodec.Limits{MaxMaps: 40}, &log)
	h.DocumentBudget.ordinary = 0
	decoded, release, _, err := h.DecodeUploadData(t.Context(), "", pack(41), utils.SupportedDataUploadServerJP, nil)
	release()
	if decoded != nil || !DocumentTooLarge(err) {
		t.Fatalf("decoded %v, err %v", decoded, err)
	}
	if got := log.String(); !strings.Contains(got, "43 values and 41 maps") || strings.Contains(got, "secretField") {
		t.Fatalf("log = %q", got)
	}
	if !h.DocumentBudget.idle() {
		t.Fatal("a refused document holds a part of the budget")
	}
	if !DocumentTooLarge(fmt.Errorf("store: %w", &gamedata.ColumnLimitError{})) {
		t.Fatal("a value with too many columns is not too large")
	}
	if DocumentTooLarge(errors.New("malformed")) || DocumentTooLarge(nil) {
		t.Fatal("other errors count as too large")
	}
}

// ★ Ordinary uploads never wait. Large ones wait for room, for a bounded time,
// and a share is given back.
func TestLargeDocumentsShareABudget(t *testing.T) {
	h, pack := limitedDataHandler(t, msgpackcodec.Limits{}, io.Discard)
	large, ordinary := pack(11), pack(2)
	var cost int64
	if _, err := h.ServerCryptor.UnpackAdmitted(large, utils.SupportedDataUploadServerJP, func(size msgpackcodec.Size) error {
		cost = documentCost(size, false)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	total := 2*cost + cost/2
	h.DocumentBudget = NewDocumentBudget(total)
	h.DocumentBudget.ordinary, h.DocumentBudget.wait = cost-1, 20*time.Millisecond
	callers := 0
	decode := func(ctx context.Context, raw []byte) (func(), error) {
		callers++
		_, release, _, err := h.DecodeUploadData(ctx, fmt.Sprint(callers), raw, utils.SupportedDataUploadServerJP, nil)
		return release, err
	}

	var releases []func()
	for range 2 {
		release, err := decode(t.Context(), large)
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
	}
	if release, err := decode(t.Context(), ordinary); err != nil {
		t.Fatalf("an ordinary upload waited: %v", err)
	} else {
		release()
	}
	if _, err := decode(t.Context(), large); !errors.Is(err, ErrLargeDocumentsBusy) || DocumentTooLarge(err) {
		t.Fatalf("a large document over the budget: %v", err)
	}

	// A caller with a deadline of its own waits longer than a request.
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	waited := make(chan error, 1)
	go func() {
		release, err := decode(ctx, large)
		release()
		waited <- err
	}()
	select {
	case err := <-waited:
		t.Fatalf("the wait ended after the time of a request: %v", err)
	case <-time.After(5 * h.DocumentBudget.wait):
	}
	releases[0]()
	if err := <-waited; err != nil {
		t.Fatalf("the freed room was not taken: %v", err)
	}
	releases[1]()
	releases[1]() // a second call gives back nothing
	if !h.DocumentBudget.idle() {
		t.Fatal("a part of the budget is still held")
	}

	// Over the whole budget a document is admitted alone, not never.
	if release, err := decode(t.Context(), pack(1000)); err != nil || h.DocumentBudget.idle() {
		t.Fatalf("a document over the whole budget: %v", err)
	} else {
		release()
	}

	// A document that cannot be read after it was admitted gives its share back.
	array, err := h.ServerCryptor.Pack(make([]any, 100), utils.SupportedDataUploadServerJP)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decode(t.Context(), array); err == nil || errors.Is(err, ErrLargeDocumentsBusy) || !h.DocumentBudget.idle() {
		t.Fatalf("err = %v, or its share is still held", err)
	}
}

// A caller that cannot go on after the wait does not keep the room it got.
func TestDocumentBudgetIsGivenBackWhenTheCallerCannotResume(t *testing.T) {
	b := NewDocumentBudget(10)
	b.ordinary = 0
	first, err := b.admit(t.Context(), "first", 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	gone := errors.New("no place left")
	_, err = b.admit(t.Context(), "second", 10, func(wait func() error) error {
		first()
		return errors.Join(wait(), gone)
	})
	if !errors.Is(err, gone) || errors.Is(err, ErrLargeDocumentsBusy) || !b.idle() {
		t.Fatalf("err = %v, or its share is still held", err)
	}
}

// ★ Large documents of one caller go one after the other. Somebody else's waits for
// one of them, not for all.
func TestLargeDocumentsGoRoundTheCallers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewDocumentBudget(10)
		b.ordinary = 0
		first, err := b.admit(t.Context(), "busy", 10, nil)
		if err != nil {
			t.Fatal(err)
		}
		var order []string
		var refused int
		work := func(ctx context.Context, caller string) {
			release, err := b.admit(ctx, caller, 10, nil)
			if err != nil {
				if !errors.Is(err, ErrLargeDocumentsBusy) {
					t.Error(err)
				}
				refused++
				return
			}
			order = append(order, caller)
			time.Sleep(time.Second)
			release()
		}
		for range largeDocumentWaitersPerCaller + 3 {
			go work(t.Context(), "busy")
			synctest.Wait()
		}
		if refused != 3 || b.turns.Waiting() != largeDocumentWaitersPerCaller {
			t.Errorf("%d refused, %d wait for a turn", refused, b.turns.Waiting())
		}
		// Whoever has a deadline of its own cannot be asked to come back.
		patient, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		go work(patient, "busy")
		synctest.Wait()
		go work(t.Context(), "other")
		synctest.Wait()
		first()
		time.Sleep(time.Minute)
		synctest.Wait()
		if want := []string{"other", "busy", "busy", "busy", "busy", "busy"}; !slices.Equal(order, want) || refused != 3 {
			t.Errorf("served %v, want %v; %d refused", order, want, refused)
		}
		if !b.idle() {
			t.Error("a part of the budget is still held")
		}
	})
}

// ★ Every waiting document holds its upload, so there is a limit however many
// callers there are.
func TestOnlySoManyLargeDocumentsWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewDocumentBudget(10)
		b.ordinary = 0
		ctx, cancel := context.WithCancel(t.Context())
		var admitted, refused atomic.Int32
		for i := range 100 {
			go func() {
				release, err := b.admit(ctx, fmt.Sprint(i), 10, nil)
				if err != nil {
					refused.Add(1)
					return
				}
				admitted.Add(1)
				<-ctx.Done()
				release()
			}()
			synctest.Wait()
		}
		if waiting := 100 - admitted.Load() - refused.Load(); admitted.Load() != 1 || waiting != largeDocumentTurns-1+largeDocumentWaiters {
			t.Errorf("%d admitted, %d refused, %d wait", admitted.Load(), refused.Load(), waiting)
		}
		cancel()
		synctest.Wait()
		if !b.idle() {
			t.Error("a part of the budget is still held")
		}
	})
}

// msgpackRows is {"userGamedata":{},"userCards":[row, row, ...]}.
func msgpackRows(row []byte, rows int) []byte {
	doc := append([]byte{0x82, 0xac}, "userGamedata"...)
	doc = append(append(doc, 0x80, 0xa9), "userCards"...)
	doc = binary.BigEndian.AppendUint32(append(doc, 0xdd), uint32(rows))
	return append(doc, bytes.Repeat(row, rows)...)
}

// A positional row is two bytes and no map until it is restored, and then takes
// over 300. Ten uploads of 1.9 MiB went past the admission and took 3.3 GiB.
func TestRowsToRestoreCountForTheAdmission(t *testing.T) {
	h, _ := limitedDataHandler(t, msgpackcodec.Limits{}, io.Discard)
	h.SuiteRestoreService = NewSuiteRestoreService(SuiteRestoreServiceOptions{StructuresFile: map[string]string{"cn": writeTestSuiteSchema(t, t.TempDir())}})
	h.DocumentBudget.wait = 20 * time.Millisecond
	doc := msgpackRows([]byte{0x91, 0x00}, nuverserestore.DefaultMaxRows)
	size, err := msgpackcodec.ValidateGenericDecode(doc, msgpackcodec.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if plain, restored := documentCost(size, false), documentCost(size, true); plain > 100<<20 || restored < 300<<20 {
		t.Fatalf("cost = %d MiB decoded, %d MiB restored", plain>>20, restored>>20)
	}
	raw, err := h.ServerCryptor.Pack(doc, utils.SupportedDataUploadServerCN)
	if err != nil {
		t.Fatal(err)
	}
	_, release, _, err := h.DecodeUploadData(t.Context(), "first", raw, utils.SupportedDataUploadServerCN, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, _, _, err := h.DecodeUploadData(t.Context(), "second", raw, utils.SupportedDataUploadServerCN, nil); !errors.Is(err, ErrLargeDocumentsBusy) {
		t.Fatalf("a second such document was decoded next to the first: %v", err)
	}
}

func liveHeap() int64 {
	runtime.GC()
	runtime.GC() // empties the buffer pools as well
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return int64(stats.HeapAlloc)
}

// The budget is worth as much as the estimate behind it. An uploader may choose
// the shape that costs most for its estimate, so none may take much more.
func TestDocumentCostCoversTheDecodedDocument(t *testing.T) {
	h, _ := limitedDataHandler(t, msgpackcodec.Limits{}, io.Discard)
	h.SuiteRestoreService = NewSuiteRestoreService(SuiteRestoreServiceOptions{StructuresFile: map[string]string{"cn": writeTestSuiteSchema(t, t.TempDir())}})
	wideMap := func(entries int) []byte {
		out := []byte{0xde, byte(entries >> 8), byte(entries)}
		for i := range entries {
			out = append(out, 0xa2, byte('a'+i/26), byte('a'+i%26), 0xcd, 0x7f, 0xff) // a boxed number
		}
		return out
	}
	const items = 20_000
	for name, row := range map[string][]byte{
		"empty rows":          {0x90},
		"rows of one":         {0x91, 0x00},
		"rows of a number":    {0x91, 0xce, 1, 2, 3, 4},
		"empty maps":          {0x80},
		"maps of one":         {0x81, 0xa0, 0xc0},
		"maps of 8":           wideMap(8),
		"maps of 9":           wideMap(9),
		"maps of 15":          wideMap(15),
		"maps of 29":          wideMap(29),
		"short strings":       {0xa1, 'x'},
		"strings":             append([]byte{0xb8}, "abcdefghijklmnopqrstuvwx"...),
		"binaries":            {0xc4, 1, 0},
		"numbers":             {0xcf, 1, 2, 3, 4, 5, 6, 7, 8},
		"nil":                 {0xc0},
		"nested empty arrays": {0x92, 0x90, 0x90},
		"nested maps":         {0x81, 0xa1, 'k', 0x81, 0xa1, 'k', 0x80},
	} {
		doc := msgpackRows(row, items)
		size, err := msgpackcodec.ValidateGenericDecode(doc, msgpackcodec.Limits{})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		cost := documentCost(size, true)
		raw, err := h.ServerCryptor.Pack(doc, utils.SupportedDataUploadServerCN)
		if err != nil {
			t.Fatal(err)
		}
		before := liveHeap()
		decoded, release, _, err := h.DecodeUploadData(t.Context(), "", raw, utils.SupportedDataUploadServerCN, nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		restored, _, err := h.SuiteRestoreService.Restore(utils.SupportedDataUploadServerCN, decoded, SuiteRestoreOptions{})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		took := liveHeap() - before
		runtime.KeepAlive(restored)
		release()
		t.Logf("%s: took %d bytes each, estimated %d", name, took/items, cost/items)
		// The race detector makes the smallest allocations larger.
		if took > cost*3/2+128<<10 {
			t.Errorf("%s: took %d bytes, estimated %d", name, took, cost)
		}
	}
}

func TestPreHandleDataRefusesTooManyRowsToRestore(t *testing.T) {
	service := NewSuiteRestoreService(SuiteRestoreServiceOptions{
		StructuresFile: map[string]string{"cn": writeTestSuiteSchema(t, t.TempDir())},
		MaxRows:        2,
	})
	h := &DataHandler{SuiteRestoreService: service}
	userID := int64(1)
	for rows, refused := range map[int]bool{2: false, 3: true} {
		items := make([]any, rows)
		for i := range items {
			items[i] = []any{}
		}
		data := map[string]any{"userGamedata": map[string]any{}, "userCards": items}
		_, err := h.PreHandleData(data, &userID, &userID, utils.SupportedDataUploadServerCN, utils.UploadDataTypeSuite)
		if (err != nil) != refused || DocumentTooLarge(err) != refused {
			t.Errorf("%d rows: %v", rows, err)
		}
	}
}
