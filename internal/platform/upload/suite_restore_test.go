package upload

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/msgpackcodec"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata/gamemerge"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

func TestSuiteRestoreServiceLoadStatusTracksFailures(t *testing.T) {
	tmpDir := t.TempDir()
	validPath := writeTestSuiteSchema(t, tmpDir)
	missingPath := filepath.Join(tmpDir, "missing.json")

	service := NewSuiteRestoreService(SuiteRestoreServiceOptions{
		StructuresFile: map[string]string{
			"jp": validPath,
			"en": missingPath,
			"tw": "",
		},
	})

	loadedRegions, failures := service.LoadStatus()
	if loadedRegions != 1 {
		t.Fatalf("loadedRegions = %d, want %d", loadedRegions, 1)
	}
	if len(failures) != 1 {
		t.Fatalf("len(failures) = %d, want %d", len(failures), 1)
	}
	if _, ok := failures["en"]; !ok {
		t.Fatalf("failures does not include region %q", "en")
	}
	if _, ok := failures["jp"]; ok {
		t.Fatalf("failures should not include region %q", "jp")
	}
}

func TestLoadSuiteRestorerSupportsStructToolSchema(t *testing.T) {
	tmpDir := t.TempDir()
	schemaPath := writeTestSuiteSchema(t, tmpDir)

	restorer, err := loadSuiteRestorer(schemaPath)
	if err != nil {
		t.Fatalf("loadSuiteRestorer returned error: %v", err)
	}

	data := map[string]any{
		"userCards": []any{[]any{int64(100), int64(30)}},
	}
	restored := restorer.RestoreFields(data)
	card, ok := restored["userCards"].([]any)[0].(map[string]any)
	if !ok {
		t.Fatalf("userCards should be restored to map, got %#v", restored["userCards"])
	}
	if card["cardId"] != int64(100) || card["level"] != int64(30) {
		t.Fatalf("unexpected restored card: %#v", card)
	}
}

func testStructToolSuiteSchema() []byte {
	return []byte(`{
	  "type": "record",
	  "name": "SuiteUser",
	  "namespace": "Sekai",
	  "fields": [
	    {
	      "name": "userCards",
	      "type": {
	        "type": "array",
	        "items": {
	          "type": "record",
	          "name": "UserCard",
	          "namespace": "Sekai",
	          "fields": [
	            {"name": "cardId", "type": "long", "msgpack_key": 0},
	            {"name": "level", "type": "int", "msgpack_key": 1}
	          ]
	        }
	      },
	      "msgpack_key": "userCards"
	    }
	  ]
	}`)
}

func writeTestSuiteSchema(t *testing.T, directory string) string {
	t.Helper()
	path := filepath.Join(directory, "suite_user.avsc")
	if err := os.WriteFile(path, testStructToolSuiteSchema(), 0600); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}
	return path
}

func TestLoadSuiteRestorerRejectsLegacyStructureJSON(t *testing.T) {
	tmpDir := t.TempDir()
	structurePath := filepath.Join(tmpDir, "legacy.json")
	if err := os.WriteFile(structurePath, []byte(`{"userCards":["cardId","level"]}`), 0600); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}

	if _, err := loadSuiteRestorer(structurePath); err == nil {
		t.Fatalf("loadSuiteRestorer should reject legacy suite structure JSON")
	}
}

func TestSuiteRestoreServiceLoadStatusReturnsFailureMapCopy(t *testing.T) {
	service := NewSuiteRestoreService(SuiteRestoreServiceOptions{
		StructuresFile: map[string]string{
			"en": filepath.Join(t.TempDir(), "missing.json"),
		},
	})

	_, failures := service.LoadStatus()
	if len(failures) != 1 {
		t.Fatalf("len(failures) = %d, want %d", len(failures), 1)
	}
	failures["en"] = "mutated"

	_, failuresAgain := service.LoadStatus()
	if failuresAgain["en"] == "mutated" {
		t.Fatalf("LoadStatus should return a copy of failures map")
	}
}

func TestSuiteRestoreServiceRestoresAllRegionsAndPreservesFields(t *testing.T) {
	schemaPath := writeTestSuiteSchema(t, t.TempDir())
	for _, region := range []harukiUtils.SupportedDataUploadServer{"jp", "en", "cn", "tw", "kr"} {
		for _, purpose := range []SuiteRestorePurpose{SuiteRestorePurposeDatabase, SuiteRestorePurposeSync} {
			t.Run(string(region)+"/"+string(purpose), func(t *testing.T) {
				service := NewSuiteRestoreService(SuiteRestoreServiceOptions{StructuresFile: map[string]string{string(region): schemaPath}})
				data := map[string]any{
					"userCostume3dShopItems":        []any{int64(123)},
					"compactUserCostume3dShopItems": map[string]any{"rows": []any{int64(456)}},
					"userCards":                     []any{[]any{int64(100), int64(30)}},
				}
				restored, report, err := service.Restore(region, data, SuiteRestoreOptions{Purpose: purpose})
				if err != nil {
					t.Fatal(err)
				}
				if !report.Enabled || !report.RestorerLoaded || report.Source != schemaPath || report.Purpose != purpose || report.RestoredFields != 1 || len(report.FailedFields) != 0 {
					t.Fatalf("unexpected report: %#v", report)
				}
				card := restored["userCards"].([]any)[0].(map[string]any)
				if card["cardId"] != int64(100) || card["level"] != int64(30) {
					t.Fatalf("unexpected card: %#v", card)
				}
				if !reflect.DeepEqual(restored["userCostume3dShopItems"], data["userCostume3dShopItems"]) || !reflect.DeepEqual(restored["compactUserCostume3dShopItems"], data["compactUserCostume3dShopItems"]) {
					t.Fatal("restoration changed unrelated fields")
				}
				if !reflect.DeepEqual(data["userCostume3dShopItems"], []any{int64(123)}) || !reflect.DeepEqual(data["compactUserCostume3dShopItems"], map[string]any{"rows": []any{int64(456)}}) {
					t.Fatal("input fields were blanked")
				}
			})
		}
	}
}

func TestSuiteRestoreServiceMissingRestorerReportsWithoutError(t *testing.T) {
	service := NewSuiteRestoreService(SuiteRestoreServiceOptions{})
	data := map[string]any{"userCards": []any{[]any{int64(100), int64(30)}}}
	restored, report, err := service.Restore(
		harukiUtils.SupportedDataUploadServerJP,
		data,
		SuiteRestoreOptions{Purpose: SuiteRestorePurposeSync},
	)
	if err != nil {
		t.Fatalf("Restore returned error: %v", err)
	}
	if report.RestorerLoaded {
		t.Fatalf("RestorerLoaded should be false, report=%#v", report)
	}
	if report.Region != "jp" || report.Purpose != SuiteRestorePurposeSync {
		t.Fatalf("report identity mismatch: %#v", report)
	}
	if restored == nil || len(restored) != len(data) {
		t.Fatalf("missing restorer should leave data unchanged, got %#v", restored)
	}
	if _, ok := restored["userCards"].([]any)[0].([]any); !ok {
		t.Fatalf("missing restorer should keep compact array, got %#v", restored["userCards"])
	}
}

func TestSuiteRestoreServiceDefensiveCopiesAndInstancesAreIsolated(t *testing.T) {
	tmpDir := t.TempDir()
	schemaPath := writeTestSuiteSchema(t, tmpDir)
	structures := map[string]string{"jp": schemaPath}

	first := NewSuiteRestoreService(SuiteRestoreServiceOptions{
		StructuresFile: structures,
	})
	structures["jp"] = filepath.Join(tmpDir, "missing-after-construction.avsc")
	structures["en"] = schemaPath

	second := NewSuiteRestoreService(SuiteRestoreServiceOptions{
		StructuresFile: map[string]string{},
	})

	data := map[string]any{
		"removeMe":  []any{1},
		"userCards": []any{[]any{int64(100), int64(30)}},
	}
	restored, report, err := first.Restore(
		harukiUtils.SupportedDataUploadServerJP,
		data,
		SuiteRestoreOptions{Purpose: SuiteRestorePurposeDatabase},
	)
	if err != nil {
		t.Fatalf("first.Restore returned error: %v", err)
	}
	if !report.Enabled || !report.RestorerLoaded || report.Source != schemaPath {
		t.Fatalf("first service observed mutated constructor inputs: %#v", report)
	}
	if len(restored["removeMe"].([]any)) != 1 {
		t.Fatalf("first service discarded unrelated fields: %#v", restored["removeMe"])
	}

	firstLoaded, firstFailures := first.LoadStatus()
	secondLoaded, secondFailures := second.LoadStatus()
	if firstLoaded != 1 || len(firstFailures) != 0 {
		t.Fatalf("first status = (%d, %#v), want one loaded and no failures", firstLoaded, firstFailures)
	}
	if secondLoaded != 0 || len(secondFailures) != 0 {
		t.Fatalf("second status = (%d, %#v), want empty isolated service", secondLoaded, secondFailures)
	}
}

func TestNilSuiteRestoreServiceFailsClosed(t *testing.T) {
	var service *SuiteRestoreService
	data := map[string]any{"userCards": []any{}}
	if _, _, err := service.Restore(
		harukiUtils.SupportedDataUploadServerJP,
		data,
		SuiteRestoreOptions{Purpose: SuiteRestorePurposeSync},
	); err == nil {
		t.Fatal("nil SuiteRestoreService should fail instead of silently skipping restoration")
	}

	loaded, failures := service.LoadStatus()
	if loaded != 0 || len(failures) != 1 {
		t.Fatalf("nil service status = (%d, %#v), want one degraded failure", loaded, failures)
	}
}

func TestZeroValueSuiteRestoreServiceFailsClosed(t *testing.T) {
	service := &SuiteRestoreService{}
	data := map[string]any{"userCards": []any{}}
	if _, _, err := service.Restore(
		harukiUtils.SupportedDataUploadServerJP,
		data,
		SuiteRestoreOptions{Purpose: SuiteRestorePurposeSync},
	); err == nil {
		t.Fatal("zero-value SuiteRestoreService should fail instead of silently skipping restoration")
	}

	loaded, failures := service.LoadStatus()
	if loaded != 0 || len(failures) != 1 {
		t.Fatalf("zero-value service status = (%d, %#v), want one degraded failure", loaded, failures)
	}
}

func preHandleSuite(t *testing.T, service *SuiteRestoreService, fields map[string]any) (map[string]any, []string) {
	t.Helper()
	var logs bytes.Buffer
	h := &DataHandler{SuiteRestoreService: service, Logger: harukiLogger.NewLogger("suite-test", "DEBUG", &logs)}
	fields["userGamedata"] = map[string]any{"userId": int64(987654321)}
	userID := int64(987654321)
	data, err := h.PreHandleData(fields, &userID, &userID, harukiUtils.SupportedDataUploadServerTW, harukiUtils.UploadDataTypeSuite)
	if err != nil {
		t.Fatal(err)
	}
	return data, strings.FieldsFunc(logs.String(), func(r rune) bool { return r == '\n' })
}

func TestSuiteUploadWarnsOnceAboutASchemaThatIsBehind(t *testing.T) {
	service := NewSuiteRestoreService(SuiteRestoreServiceOptions{StructuresFile: map[string]string{"tw": "../../../data/suite_user.avsc"}})
	matching := func() map[string]any {
		return map[string]any{"userStamps": []any{[]any{int64(31), int64(1700000000)}}}
	}
	if _, logs := preHandleSuite(t, service, matching()); len(logs) != 0 {
		t.Fatalf("a matching upload was logged: %v", logs)
	}

	upload := matching()
	upload["userHonors"] = []any{[]any{int64(41), int64(1), int64(1700000000), "secret-honor"}, []any{int64(42), int64(1), int64(1700000000)}}
	upload["userActionSets"] = []any{[]any{int64(51), int64(52), "secret-status"}}
	data, logs := preHandleSuite(t, service, upload)
	if len(logs) != 1 {
		t.Fatalf("want one line for the upload, got %d: %v", len(logs), logs)
	}
	for _, part := range []string{"WARN", "server=tw", "fields=2", "userActionSets (1 not fitting of 1 rows)", "userHonors (1 longer of 2 rows)"} {
		if !strings.Contains(logs[0], part) {
			t.Errorf("%q is missing in %s", part, logs[0])
		}
	}
	for _, value := range []string{"secret", "987654321", "1700000000", "userStamps"} {
		if strings.Contains(logs[0], value) {
			t.Errorf("%q must not be in %s", value, logs[0])
		}
	}
	// Consumers get the fields they know, or the list the game sent.
	honor := func(id int64) map[string]any {
		return map[string]any{"honorId": id, "level": int64(1), "obtainedAt": int64(1700000000)}
	}
	if want := []any{honor(41), honor(42)}; !reflect.DeepEqual(data["userHonors"], want) {
		t.Errorf("userHonors = %v, want %v", data["userHonors"], want)
	}
	if want := []any{[]any{int64(51), int64(52), "secret-status"}}; !reflect.DeepEqual(data["userActionSets"], want) {
		t.Errorf("userActionSets = %v, want %v", data["userActionSets"], want)
	}
}

// The histories keep what was merged into them, so a row under wrong names would
// stay after the schema is updated. The released schema has no positions for
// these records; the second one numbers them.
func TestUploadThatDoesNotMatchTheSchemaLeavesTheHistoriesAlone(t *testing.T) {
	numbered := filepath.Join(t.TempDir(), "numbered.avsc")
	record := func(list string, columns ...string) string {
		for i, column := range columns {
			columns[i] = fmt.Sprintf(`{"name":%q,"type":"long","msgpack_key":%d}`, column, i)
		}
		return fmt.Sprintf(`{"name":%q,"msgpack_key":%q,"type":{"type":"array","items":{"type":"record","name":"%sRecord","fields":[%s]}}}`, list, list, list, strings.Join(columns, ","))
	}
	if err := os.WriteFile(numbered, []byte(`{"type":"record","name":"SuiteUser","fields":[`+strings.Join([]string{
		record("userEvents", "eventId", "eventPoint", "rank"),
		record("userWorldBlooms", "eventId", "gameCharacterId", "worldBloomChapterPoint"),
		record("userGachas", "count", "gachaBehaviorId", "gachaId", "lastSpinAt"),
		record("userStamps", "stampId", "obtainedAt"),
	}, ",")+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	event := map[string]any{"eventId": int64(149), "eventPoint": int64(5)}
	bloom := map[string]any{"eventId": int64(149), "gameCharacterId": int64(2), "worldBloomChapterPoint": int64(5)}
	gacha := map[string]any{"count": int64(1), "gachaBehaviorId": int64(77), "gachaId": int64(900), "lastSpinAt": int64(5)}
	const all = "userEvents, userGachas, userWorldBlooms"
	for name, test := range map[string]struct {
		schema                 string
		events, blooms, gachas []any
		skipped                string // the histories the warning names
		merged                 [3]int // the records in each history after the merge
	}{
		"columns without positions": {
			"../../../data/suite_user.avsc",
			[]any{[]any{int64(150), int64(12000), int64(500), int64(0)}},
			[]any{[]any{int64(150), int64(3), int64(1), int64(9), int64(0)}},
			[]any{[]any{int64(1), int64(77), int64(901), int64(6), int64(42)}},
			all, [3]int{1, 1, 1},
		},
		"a column was inserted": {
			numbered,
			[]any{[]any{int64(9), int64(150), int64(12000), int64(500)}},
			[]any{[]any{int64(150), int64(9), int64(3), int64(1)}},
			[]any{[]any{int64(1), int64(9), int64(77), int64(901), int64(6)}},
			all, [3]int{1, 1, 1},
		},
		"a column was removed": {
			numbered,
			[]any{[]any{int64(12000), int64(500)}},
			[]any{[]any{int64(150), int64(1)}},
			[]any{[]any{int64(77), int64(901), int64(6)}},
			all, [3]int{1, 1, 1},
		},
		"only one history has such a row": {
			numbered,
			[]any{[]any{int64(150), int64(12000), int64(500)}, map[string]any{"eventId": int64(151)}},
			[]any{[]any{int64(150), int64(3), int64(1)}},
			[]any{[]any{int64(1), int64(77), int64(901), int64(6)}, []any{int64(1), int64(9), int64(77), int64(901), int64(6)}, map[string]any{"gachaId": int64(902), "gachaBehaviorId": int64(77)}},
			"userGachas", [3]int{3, 2, 2},
		},
		"every row fits": {
			numbered,
			[]any{[]any{int64(150), int64(12000), nil}},
			[]any{[]any{int64(150), int64(3), int64(1)}},
			[]any{[]any{int64(1), int64(77), int64(901), int64(6)}},
			"", [3]int{2, 2, 2},
		},
	} {
		t.Run(name, func(t *testing.T) {
			service := NewSuiteRestoreService(SuiteRestoreServiceOptions{StructuresFile: map[string]string{"tw": test.schema}})
			data, logs := preHandleSuite(t, service, map[string]any{
				"userEvents": test.events, "userWorldBlooms": test.blooms, "userGachas": test.gachas,
				"userStamps": []any{[]any{int64(31), int64(1700000000), "new"}},
			})
			// The stamps are reported in every case, and restored as far as known.
			if len(logs) != 1 || !strings.Contains(logs[0], "userStamps (1 longer of 1 rows)") {
				t.Fatalf("logs %v", logs)
			}
			if want := []any{map[string]any{"stampId": int64(31), "obtainedAt": int64(1700000000)}}; !reflect.DeepEqual(data["userStamps"], want) {
				t.Errorf("userStamps = %v, want %v", data["userStamps"], want)
			}
			_, named, _ := strings.Cut(logs[0], ", except that the positional rows of ")
			named, _, _ = strings.Cut(named, " are not added to the saved history")
			if named != test.skipped {
				t.Errorf("the warning names %q, want %q: %s", named, test.skipped, logs[0])
			}
			merge := gamemerge.JSONNormalizer{}
			events := gamemerge.Events(merge, []any{event}, data["userEvents"])
			blooms := gamemerge.WorldBlooms(merge, []any{bloom}, data["userWorldBlooms"])
			gachas := gamemerge.Gachas(merge, []any{gacha}, data["userGachas"])
			if got := [3]int{len(events), len(blooms), len(gachas)}; got != test.merged {
				t.Errorf("merged %v, want %v records: %v %v %v", got, test.merged, events, blooms, gachas)
			}
			if !reflect.DeepEqual([]any{events[0], blooms[0], gachas[0]}, []any{event, bloom, gacha}) {
				t.Errorf("the saved history changed: %v %v %v", events[0], blooms[0], gachas[0])
			}
		})
	}
}

// The uploader decides how many fields do not match.
func TestSuiteMismatchWarningIsBounded(t *testing.T) {
	var fields []string
	upload := map[string]any{}
	for i := range 3 * maxLoggedMismatches {
		name := fmt.Sprintf("field%02d", i)
		fields = append(fields, fmt.Sprintf(`{"name":%q,"msgpack_key":%q,"type":{"type":"array","items":{"type":"record","name":"R%d","fields":[{"name":"id","type":"int","msgpack_key":0}]}}}`, name, name, i))
		upload[name] = []any{[]any{"x"}}
	}
	path := filepath.Join(t.TempDir(), "wide.avsc")
	if err := os.WriteFile(path, []byte(`{"type":"record","name":"SuiteUser","fields":[`+strings.Join(fields, ",")+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	service := NewSuiteRestoreService(SuiteRestoreServiceOptions{StructuresFile: map[string]string{"tw": path}})
	_, logs := preHandleSuite(t, service, upload)
	if len(logs) != 1 || strings.Count(logs[0], "not fitting") != maxLoggedMismatches || !strings.Contains(logs[0], "fields=60") || !strings.Contains(logs[0], ", 40 more]") {
		t.Fatalf("logs %v", logs)
	}
}

// The data sync decodes the same upload a second time.
func TestDataSyncDoesNotRepeatTheMismatchWarning(t *testing.T) {
	service := NewSuiteRestoreService(SuiteRestoreServiceOptions{StructuresFile: map[string]string{"tw": writeTestSuiteSchema(t, t.TempDir())}})
	previous := harukiLogger.DefaultLogger
	t.Cleanup(func() { harukiLogger.SetDefaultLogger(previous) })
	var logs bytes.Buffer
	harukiLogger.SetDefaultLogger(harukiLogger.NewLogger("default", "DEBUG", &logs))
	raw, err := msgpackcodec.Marshal(map[string]any{"userCards": []any{[]any{1, 2, 3}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := processRestoredMsgpack(raw, harukiUtils.SupportedDataUploadServerTW, service, msgpackcodec.Limits{}, syncDecoder{}); err != nil || logs.Len() != 0 {
		t.Fatalf("err %v, logs %q", err, logs.String())
	}
}

// A region with a partly broken schema stays loaded: without a restorer all of
// its lists would be stored as arrays.
func TestSuiteRestoreServiceKeepsARegionWithABrokenRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gap.avsc")
	schema := strings.Replace(string(testStructToolSuiteSchema()), `"fields": [
	    {`, `"fields": [
	    {"name": "userGaps", "msgpack_key": "userGaps", "type": {"type": "array", "items": {"type": "record", "name": "UserGap", "fields": [
	      {"name": "a", "type": "int", "msgpack_key": 0}, {"name": "b", "type": "int", "msgpack_key": 2}]}}},
	    {`, 1)
	if err := os.WriteFile(path, []byte(schema), 0o600); err != nil {
		t.Fatal(err)
	}
	previous := harukiLogger.DefaultLogger
	t.Cleanup(func() { harukiLogger.SetDefaultLogger(previous) })
	var logs bytes.Buffer
	harukiLogger.SetDefaultLogger(harukiLogger.NewLogger("default", "DEBUG", &logs))

	service := NewSuiteRestoreService(SuiteRestoreServiceOptions{StructuresFile: map[string]string{"tw": path}})
	if loaded, failures := service.LoadStatus(); loaded != 1 || len(failures) != 0 {
		t.Fatalf("status = (%d, %v)", loaded, failures)
	}
	if got := logs.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "ERROR") || !strings.Contains(got, "rows of UserGap are not restored") {
		t.Fatalf("logs %q", got)
	}
	data, report, err := service.Restore(harukiUtils.SupportedDataUploadServerTW, map[string]any{
		"userGaps":  []any{[]any{int64(1), int64(2), int64(3)}},
		"userCards": []any{[]any{int64(100), int64(30)}},
	}, SuiteRestoreOptions{})
	if err != nil || !reflect.DeepEqual(report.FailedFields, []string{"userGaps"}) || report.RestoredFields != 1 {
		t.Fatalf("report %+v, err %v", report, err)
	}
	if !reflect.DeepEqual(data["userGaps"], []any{[]any{int64(1), int64(2), int64(3)}}) || !reflect.DeepEqual(data["userCards"], []any{map[string]any{"cardId": int64(100), "level": int64(30)}}) {
		t.Fatalf("restored %v", data)
	}
}
