package nuverserestore

import (
	"maps"
	"testing"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/msgpackcodec"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/sekai"
)

// shippedSuite returns the restorer of the schema that is released with the
// backend.
func shippedSuite(tb testing.TB) *SuiteRestorer {
	tb.Helper()
	r, err := NewSuiteFromFile("../../../data/suite_user.avsc")
	if err != nil {
		tb.Fatal(err)
	}
	return r
}

func repeatRows(n int, row func(i int) any) []any {
	rows := make([]any, n)
	for i := range rows {
		rows[i] = row(i)
	}
	return rows
}

// suiteDocument has the shape and the size of a large suite that needs
// restoring: 23,000 positional rows, and 20,000 records the game sends as maps.
// It went through the codec, so its values have the types an upload has.
func suiteDocument(tb testing.TB) map[string]any {
	tb.Helper()
	episode := func(i int) any { return []any{"unit_story", 1000 + i, "already_read", i%2 == 0} }
	raw, err := msgpackcodec.Marshal(map[string]any{
		"userCards": repeatRows(1200, func(i int) any {
			return []any{i, 60, 1000, 210000, 4, 0, 12000, 5, "done", "special_training", 0, 1700000000000 + i, []any{
				[]any{2 * i, "already_read", []any{}, true},
				[]any{2*i + 1, "can_not_read", []any{"not_enough_level"}, false},
			}}
		}),
		"userUnitEpisodeStatuses":         repeatRows(1500, episode),
		"userEventEpisodeStatuses":        repeatRows(2500, episode),
		"userArchiveEventEpisodeStatuses": repeatRows(1500, episode),
		"userMusicVocals":                 repeatRows(1700, func(i int) any { return []any{i, 2 * i} }),
		"userHonors":                      repeatRows(700, func(i int) any { return []any{i, 1, 1700000000000 + i} }),
		"userStamps":                      repeatRows(1000, func(i int) any { return []any{i, 1700000000000 + i} }),
		"userReleaseConditions":           repeatRows(4000, func(i int) any { return []any{100000 + i, 1700000000000 + i} }),
		"userMysekaiCharacterTalks":       repeatRows(4000, func(i int) any { return []any{i, true} }),
		"userMaterialExchanges":           repeatRows(900, func(i int) any { return []any{i, nil} }),
		"userShops": repeatRows(20, func(i int) any {
			return []any{i, repeatRows(60, func(j int) any { return []any{j, nil, "sold_out"} })}
		}),
		"userAreas": repeatRows(20, func(i int) any {
			return map[string]any{
				"areaId":     i,
				"actionSets": repeatRows(20, func(j int) any { return []any{j, "already_read"} }),
				"areaItems":  repeatRows(5, func(j int) any { return map[string]any{"areaItemId": j, "level": 15} }),
			}
		}),
		"userMaterials": repeatRows(300, func(i int) any { return map[string]any{"materialId": i, "quantity": 100 * i} }),
		"userMusicAchievements": repeatRows(19500, func(i int) any {
			return map[string]any{"musicId": i / 8, "musicAchievementId": i % 8}
		}),
		"userGamedata": map[string]any{"userId": 7486493092749597481, "name": "player"},
	})
	if err != nil {
		tb.Fatal(err)
	}
	doc, err := sekai.UnpackMsgpack(raw, msgpackcodec.Limits{})
	if err != nil {
		tb.Fatal(err)
	}
	return doc.(map[string]any)
}

// The restore replaces the fields it changes, and only the areas are maps whose
// contents it changes in place, so a copy of both is a fresh document.
func freshCopy(doc map[string]any) map[string]any {
	fresh := maps.Clone(doc)
	areas := doc["userAreas"].([]any)
	fresh["userAreas"] = repeatRows(len(areas), func(i int) any { return maps.Clone(areas[i].(map[string]any)) })
	return fresh
}

func BenchmarkSuiteRestore(b *testing.B) {
	r := shippedSuite(b)
	doc := suiteDocument(b)
	b.ReportAllocs()
	for b.Loop() {
		if _, _, err := r.RestoreFieldsWithLimit(freshCopy(doc), 0); err != nil {
			b.Fatal(err)
		}
	}
}
