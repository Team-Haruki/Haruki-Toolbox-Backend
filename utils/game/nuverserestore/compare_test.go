package nuverserestore

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/msgpackcodec"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/sekai"
)

const (
	compareTestAESKeyHex = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
	compareTestAESIVHex  = "0102030405060708090a0b0c0d0e0f10"
)

func compareTestServerCryptor() sekai.ServerCryptor {
	return sekai.NewServerCryptor(sekai.ServerCryptorConfig{Regions: map[string]harukiUtils.CryptoMaterial{"jp": {Key: compareTestAESKeyHex, IV: compareTestAESIVHex}, "tw": {Key: compareTestAESKeyHex, IV: compareTestAESIVHex}, "kr": {Key: compareTestAESKeyHex, IV: compareTestAESIVHex}, "cn": {Key: compareTestAESKeyHex, IV: compareTestAESIVHex}, "en": {Key: compareTestAESKeyHex, IV: compareTestAESIVHex}}})
}

func TestCompareSuiteRestoreReportsShapeChanges(t *testing.T) {
	dir := t.TempDir()
	schemaPath := filepath.Join(dir, "schema.json")
	samplePath := filepath.Join(dir, "sample.msgpack")

	if err := os.WriteFile(schemaPath, readTestdata(t, "suite_schema.avro.json"), 0o600); err != nil {
		t.Fatalf("write schema: %v", err)
	}

	msgpackBytes, err := msgpackcodec.Marshal(map[string]any{
		"userCards": []any{
			[]any{int64(100), int64(30), []any{[]any{int64(1), "read"}}},
		},
	})
	if err != nil {
		t.Fatalf("marshal sample: %v", err)
	}
	if err := os.WriteFile(samplePath, msgpackBytes, 0o600); err != nil {
		t.Fatalf("write sample msgpack: %v", err)
	}

	report, err := CompareSuiteRestore(CompareOptions{
		SampleMsgpackPath: samplePath,
		SchemaPath:        schemaPath,
	})
	if err != nil {
		t.Fatalf("CompareSuiteRestore returned error: %v", err)
	}
	if report.GeneratedStructureCount != 2 {
		t.Fatalf("generated structure count = %d, want 2", report.GeneratedStructureCount)
	}
	if report.ComparedTopLevelFields == 0 {
		t.Fatalf("expected compared fields")
	}
	if len(report.AddedFields) != 0 || len(report.RemovedFields) != 0 || len(report.TypeChanged) != 0 {
		t.Fatalf("single-schema compare should not report diffs: %#v", report)
	}
	if _, err := report.MarshalJSONDeterministic(); err != nil {
		t.Fatalf("marshal report: %v", err)
	}
}

func TestCompareSuiteRestoreWithBaselineSchemaReportsChanges(t *testing.T) {
	dir := t.TempDir()
	baselinePath := filepath.Join(dir, "baseline.avsc")
	schemaPath := filepath.Join(dir, "schema.avsc")
	samplePath := filepath.Join(dir, "sample.msgpack")

	if err := os.WriteFile(baselinePath, []byte(`{
	  "type": "record",
	  "name": "SuiteUser",
	  "fields": [
	    {
	      "name": "userCards",
	      "type": {
	        "type": "array",
	        "items": {
	          "type": "record",
	          "name": "UserCard",
	          "fields": [
	            {"name": "cardId", "type": "long", "msgpack_key": 0},
	            {"name": "level", "type": "int", "msgpack_key": 1}
	          ]
	        }
	      },
	      "msgpack_key": "userCards"
	    }
	  ]
	}`), 0o600); err != nil {
		t.Fatalf("write baseline schema: %v", err)
	}
	if err := os.WriteFile(schemaPath, readTestdata(t, "suite_schema.avro.json"), 0o600); err != nil {
		t.Fatalf("write schema: %v", err)
	}

	msgpackBytes, err := msgpackcodec.Marshal(map[string]any{
		"userCards": []any{
			[]any{int64(100), int64(30), []any{[]any{int64(1), "read"}}},
		},
	})
	if err != nil {
		t.Fatalf("marshal sample: %v", err)
	}
	if err := os.WriteFile(samplePath, msgpackBytes, 0o600); err != nil {
		t.Fatalf("write sample msgpack: %v", err)
	}

	report, err := CompareSuiteRestore(CompareOptions{
		SampleMsgpackPath:  samplePath,
		BaselineSchemaPath: baselinePath,
		SchemaPath:         schemaPath,
	})
	if err != nil {
		t.Fatalf("CompareSuiteRestore returned error: %v", err)
	}
	if !containsString(report.AddedFields, "userCards[].episodes") {
		t.Fatalf("expected generated nested field to be reported as added, got %#v", report.AddedFields)
	}
}

func TestCompareSuiteRestoreReportsRowsThatDoNotMatchTheSchema(t *testing.T) {
	samplePath := filepath.Join(t.TempDir(), "sample.msgpack")
	msgpackBytes, err := msgpackcodec.Marshal(map[string]any{
		"userCards":  []any{[]any{int64(100), "moved", []any{}}, []any{int64(101), int64(30), []any{}}},
		"userHonors": []any{[]any{int64(1), int64(5), "new"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(samplePath, msgpackBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	report, err := CompareSuiteRestore(CompareOptions{SampleMsgpackPath: samplePath, SchemaPath: "testdata/suite_schema.avro.json"})
	if err != nil {
		t.Fatal(err)
	}
	want := []FieldError{{"userCards", "1 not fitting of 2 rows"}, {"userHonors", "1 longer of 1 rows"}}
	if !slices.Equal(report.RestoreFailed, want) {
		t.Fatalf("restore failed = %v, want %v", report.RestoreFailed, want)
	}
}

// The sample does not hold the list, so only the schema can show the problem.
func TestCompareSuiteRestoreReportsRecordsWithUnusableKeys(t *testing.T) {
	dir := t.TempDir()
	schemaPath, samplePath := filepath.Join(dir, "gap.avsc"), filepath.Join(dir, "sample.msgpack")
	schema := `{"type":"record","name":"SuiteUser","fields":[
		{"name":"userGaps","msgpack_key":"userGaps","type":` + recordsOf("UserGap", `{"name":"a","type":"int","msgpack_key":0},{"name":"b","type":"int","msgpack_key":2}`) + `},
		{"name":"userStamps","msgpack_key":"userStamps","type":` + recordsOf("UserStamp", `{"name":"stampId","type":"int","msgpack_key":0}`) + `}]}`
	sample, err := msgpackcodec.Marshal(map[string]any{"userStamps": []any{[]any{int64(1)}}})
	if err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string][]byte{schemaPath: []byte(schema), samplePath: sample} {
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	report, err := CompareSuiteRestore(CompareOptions{SampleMsgpackPath: samplePath, SchemaPath: schemaPath})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(report.BrokenRecords, []string{"UserGap"}) || len(report.RestoreFailed) != 0 {
		t.Fatalf("broken records %v, restore failed %v", report.BrokenRecords, report.RestoreFailed)
	}
	out, err := report.MarshalJSONDeterministic()
	if err != nil || !strings.Contains(string(out), `"brokenRecords": [`) {
		t.Fatalf("report %s, err %v", out, err)
	}
}

func TestCompareSuiteRestoreReportGolden(t *testing.T) {
	dir := t.TempDir()
	baselinePath := filepath.Join(dir, "baseline.avsc")
	schemaPath := filepath.Join(dir, "schema.avsc")
	samplePath := filepath.Join(dir, "minimal_suite_sample.msgpack")

	if err := os.WriteFile(baselinePath, readTestdata(t, "baseline_schema.avro.json"), 0o600); err != nil {
		t.Fatalf("write baseline schema: %v", err)
	}
	if err := os.WriteFile(schemaPath, readTestdata(t, "suite_schema.avro.json"), 0o600); err != nil {
		t.Fatalf("write schema: %v", err)
	}

	msgpackBytes, err := msgpackcodec.Marshal(map[string]any{
		"userCards": []any{
			[]any{int64(100), int64(30), []any{[]any{int64(1), "read"}}},
		},
	})
	if err != nil {
		t.Fatalf("marshal sample: %v", err)
	}
	if err := os.WriteFile(samplePath, msgpackBytes, 0o600); err != nil {
		t.Fatalf("write sample msgpack: %v", err)
	}

	report, err := CompareSuiteRestore(CompareOptions{
		SampleMsgpackPath:  samplePath,
		BaselineSchemaPath: baselinePath,
		SchemaPath:         schemaPath,
	})
	if err != nil {
		t.Fatalf("CompareSuiteRestore returned error: %v", err)
	}
	report.BaselineSchemaPath = "testdata/baseline_schema.avro.json"
	report.SchemaPath = "testdata/suite_schema.avro.json"
	report.SampleMsgpackPath = "testdata/minimal_suite_sample.msgpack"
	got, err := report.MarshalJSONDeterministic()
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	if golden := readTestdata(t, "compare_report.golden.json"); !bytes.Equal(bytes.TrimSpace(got), bytes.TrimSpace(golden)) {
		t.Fatalf("compare report differs from golden\n got: %s\nwant: %s", got, golden)
	}
}

func TestCompareSuiteRestoreRawUploadInput(t *testing.T) {
	dir := t.TempDir()
	schemaPath := filepath.Join(dir, "schema.json")
	samplePath := filepath.Join(dir, "sample.raw")

	if err := os.WriteFile(schemaPath, readTestdata(t, "suite_schema.avro.json"), 0o600); err != nil {
		t.Fatalf("write schema: %v", err)
	}

	msgpackBytes, err := msgpackcodec.Marshal(map[string]any{
		"userCards": []any{[]any{int64(100), int64(30)}},
	})
	if err != nil {
		t.Fatalf("marshal sample: %v", err)
	}
	cryptor, err := sekai.NewSekaiCryptorFromHex(
		compareTestAESKeyHex,
		compareTestAESIVHex,
	)
	if err != nil {
		t.Fatalf("create cryptor: %v", err)
	}
	rawUpload, err := cryptor.Pack(msgpackBytes)
	if err != nil {
		t.Fatalf("pack raw upload: %v", err)
	}
	if err := os.WriteFile(samplePath, rawUpload, 0o600); err != nil {
		t.Fatalf("write raw upload sample: %v", err)
	}

	report, err := CompareSuiteRestore(CompareOptions{
		SampleMsgpackPath: samplePath,
		SchemaPath:        schemaPath,
		InputFormat:       InputFormatRawUpload,
		Server:            harukiUtils.SupportedDataUploadServerJP,
		ServerCryptor:     compareTestServerCryptor(),
	})
	if err != nil {
		t.Fatalf("CompareSuiteRestore raw upload returned error: %v", err)
	}
	if report.GeneratedStructureCount != 2 {
		t.Fatalf("generated structure count = %d, want 2", report.GeneratedStructureCount)
	}
}

func TestCompareSuiteRestoreRawUploadFixtureGolden(t *testing.T) {
	dir := t.TempDir()
	samplePath := filepath.Join(dir, "minimal_suite_sample.raw")
	rawUpload, err := hex.DecodeString(strings.TrimSpace(string(readTestdata(t, "minimal_suite_sample.raw_upload.hex"))))
	if err != nil {
		t.Fatalf("decode raw upload hex fixture: %v", err)
	}
	if err := os.WriteFile(samplePath, rawUpload, 0o600); err != nil {
		t.Fatalf("write raw upload sample: %v", err)
	}

	report, err := CompareSuiteRestore(CompareOptions{
		SampleMsgpackPath:  samplePath,
		BaselineSchemaPath: "testdata/baseline_schema.avro.json",
		SchemaPath:         "testdata/suite_schema.avro.json",
		InputFormat:        InputFormatRawUpload,
		Server:             harukiUtils.SupportedDataUploadServerJP,
		ServerCryptor:      compareTestServerCryptor(),
	})
	if err != nil {
		t.Fatalf("CompareSuiteRestore raw upload fixture returned error: %v", err)
	}
	report.SampleMsgpackPath = "testdata/minimal_suite_sample.raw_upload.hex"
	got, err := report.MarshalJSONDeterministic()
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	if golden := readTestdata(t, "raw_upload_compare_report.golden.json"); !bytes.Equal(bytes.TrimSpace(got), bytes.TrimSpace(golden)) {
		t.Fatalf("raw upload compare report differs from golden\n got: %s\nwant: %s", got, golden)
	}
}

func containsString(values []string, needle string) bool {
	for _, value := range values {
		if value == needle {
			return true
		}
	}
	return false
}
