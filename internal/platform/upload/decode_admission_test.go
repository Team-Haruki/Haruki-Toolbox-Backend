package upload

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/msgpackcodec"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/sekai"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

func limitedDataHandler(t *testing.T, limits msgpackcodec.Limits, log *bytes.Buffer) (*DataHandler, func(maps int) []byte) {
	t.Helper()
	cryptor := sekai.NewServerCryptor(sekai.ServerCryptorConfig{
		Regions:      map[string]utils.CryptoMaterial{"jp": {Key: "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff", IV: "0102030405060708090a0b0c0d0e0f10"}},
		DecodeLimits: limits,
	})
	h := &DataHandler{ServerCryptor: cryptor, Logger: harukiLogger.NewLogger("test", "INFO", log)}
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

func TestDecodeUploadRefusesAnOversizedDocumentAndLogsItsCounts(t *testing.T) {
	var log bytes.Buffer
	h, pack := limitedDataHandler(t, msgpackcodec.Limits{MaxMaps: 40}, &log)
	decoded, release, _, err := h.DecodeUploadData(t.Context(), pack(41), utils.SupportedDataUploadServerJP)
	release()
	if decoded != nil || !DocumentTooLarge(err) {
		t.Fatalf("decoded %v, err %v", decoded, err)
	}
	if got := log.String(); !bytes.Contains(log.Bytes(), []byte("43 values and 41 maps")) || bytes.Contains(log.Bytes(), []byte("secretField")) {
		t.Fatalf("log = %q", got)
	}
	if len(largeDocuments) != 0 {
		t.Fatal("a refused document holds a slot")
	}
	if !DocumentTooLarge(fmt.Errorf("store: %w", &gamedata.ColumnLimitError{})) {
		t.Fatal("a value with too many columns is not too large")
	}
	if DocumentTooLarge(errors.New("malformed")) || DocumentTooLarge(nil) {
		t.Fatal("other errors count as too large")
	}
}

// ★ Ordinary uploads never wait; more than largeDocumentSlots large documents
// are never decoded at the same time, and a slot is given back.
func TestLargeDocumentsShareAFewSlots(t *testing.T) {
	h, pack := limitedDataHandler(t, msgpackcodec.Limits{MaxMaps: 40}, &bytes.Buffer{})
	large, ordinary := pack(11), pack(10)

	var releases []func()
	for range largeDocumentSlots {
		_, release, _, err := h.DecodeUploadData(t.Context(), large, utils.SupportedDataUploadServerJP)
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
	}
	if _, release, _, err := h.DecodeUploadData(t.Context(), ordinary, utils.SupportedDataUploadServerJP); err != nil {
		t.Fatalf("an ordinary upload waited: %v", err)
	} else {
		release()
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, release, _, err := h.DecodeUploadData(ctx, large, utils.SupportedDataUploadServerJP); !errors.Is(err, context.DeadlineExceeded) || DocumentTooLarge(err) {
		t.Fatalf("a large document over the slots: %v", err)
	} else {
		release()
	}

	waited := make(chan error, 1)
	go func() {
		_, release, _, err := h.DecodeUploadData(t.Context(), large, utils.SupportedDataUploadServerJP)
		release()
		waited <- err
	}()
	releases[0]()
	if err := <-waited; err != nil {
		t.Fatalf("the freed slot was not taken: %v", err)
	}
	releases[1]()
	if len(largeDocuments) != 0 {
		t.Fatalf("%d slots are still held", len(largeDocuments))
	}

	// A document that cannot be read after it was admitted gives its slot back.
	array, err := h.ServerCryptor.Pack(make([]any, 1), utils.SupportedDataUploadServerJP)
	if err != nil {
		t.Fatal(err)
	}
	h.ServerCryptor = sekai.NewServerCryptor(sekai.ServerCryptorConfig{
		Regions:      map[string]utils.CryptoMaterial{"jp": {Key: "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff", IV: "0102030405060708090a0b0c0d0e0f10"}},
		DecodeLimits: msgpackcodec.Limits{MaxValues: 2},
	})
	if _, release, _, err := h.DecodeUploadData(t.Context(), array, utils.SupportedDataUploadServerJP); err == nil || len(largeDocuments) != 0 {
		t.Fatalf("err = %v, %d slots held", err, len(largeDocuments))
	} else {
		release()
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
