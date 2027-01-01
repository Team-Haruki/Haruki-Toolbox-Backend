package gamedata

import (
	json "encoding/json/v2"
	"os"
	"testing"

	"github.com/shamaton/msgpack/v3"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsonvalue"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/msgpackcodec"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata/catalog"
)

// benchDocument is a suite upload as it arrives: the document of
// GAMEDATA_BENCH_DOCUMENT (a JSON file) if that is set, otherwise one with the
// size and the shape of the largest real ones, about 13 MB as JSON.
func benchDocument(b *testing.B) []byte {
	b.Helper()
	doc := map[string]any{"userGamedata": map[string]any{"userId": int64(7486493092749597481), "name": "\u30df\u30af"}, "upload_time": int64(1766600000)}
	if path := os.Getenv("GAMEDATA_BENCH_DOCUMENT"); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			b.Fatal(err)
		}
		if err := json.Unmarshal(raw, &doc, jsonvalue.Numbers); err != nil {
			b.Fatal(err)
		}
	} else {
		for key, rows := range map[string]int{"userCostume3dStatuses": 80_000, "userCostume3dShopItems": 30_000, "userCharacterMissionV2Statuses": 25_000, "userMusicResults": 12_000, "userBrandNewKey": 200} {
			records := make([]any, rows)
			for i := range records {
				records[i] = map[string]any{"userId": int64(7486493092749597481), "costume3dId": int64(i), "status": "no_possession", "obtainedAt": int64(1766600000000 + i)}
			}
			doc[key] = records
		}
	}
	packed, err := msgpack.Marshal(plainNumbers(doc))
	if err != nil {
		b.Fatal(err)
	}
	return packed
}

// plainNumbers replaces the number texts of a JSON file by the numbers that a
// game client sends.
func plainNumbers(value any) any {
	switch v := value.(type) {
	case map[string]any:
		for key, element := range v {
			v[key] = plainNumbers(element)
		}
	case []any:
		for i, element := range v {
			v[i] = plainNumbers(element)
		}
	case jsonvalue.Number:
		if n, err := v.Int64(); err == nil {
			return n
		}
		n, _ := v.Float64()
		return n
	}
	return value
}

// BenchmarkUploadChecksAndEncoding covers what an upload passes between the
// decrypted bytes and the statement, apart from decoding itself.
func BenchmarkUploadChecksAndEncoding(b *testing.B) {
	packed := benchDocument(b)
	var data map[string]any
	if err := msgpackcodec.Unmarshal(packed, &data); err != nil {
		b.Fatal(err)
	}
	s := &Store{cat: catalog.Suite()}
	b.Run("measure", func(b *testing.B) {
		b.SetBytes(int64(len(packed)))
		b.ReportAllocs()
		for b.Loop() {
			if _, err := msgpackcodec.ValidateGenericDecode(packed, msgpackcodec.Limits{}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("decode", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var out map[string]any
			if err := msgpackcodec.Unmarshal(packed, &out); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("encode", func(b *testing.B) {
		b.ReportAllocs()
		size := 0
		for b.Loop() {
			stats, err := s.EncodeOnly(data, WriteSuite, DefaultLimits())
			if err != nil {
				b.Fatal(err)
			}
			size = stats.Bytes
		}
		b.ReportMetric(float64(size), "json-bytes")
	})
}
