package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api/data"
	cache "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	"github.com/redis/go-redis/v9"
)

const uploadUsers = 512

var transforms = os.Getenv("BENCH_TRANSFORMS") == "1"
var schemaSuffix string

func uploadRegion() string {
	if transforms {
		return "cn"
	}
	return "jp"
}

func uploadKeys(kind string, id int64) (body, memo, fallback, index string) {
	body = cache.BuildVersionedGameDataCacheKey("public", uploadRegion(), kind, id, "", 1700000000)
	body += schemaSuffix
	if kind == "suite" {
		field := "userCards"
		if transforms {
			field = "userMusicResults"
		}
		body += ":a=" + data.PublicAllowlistDigest([]string{field, "upload_time"})
	}
	return body, cache.BuildGameDataStampMemoKey(uploadRegion(), kind, id), cache.BuildGameDataStampFallbackKey(uploadRegion(), kind, id), cache.BuildGameDataBodyIndexKey(uploadRegion(), kind, id)
}

func uploadCacheState(rc *redis.Client, kind string, first, last int, clear bool, expected int) {
	var keys []string
	for i := first; i <= last; i++ {
		body, memo, fallback, idx := uploadKeys(kind, int64(i))
		keys = append(keys, body, memo, fallback, idx)
	}
	ctx := context.Background()
	if clear {
		if err := rc.Del(ctx, keys...).Err(); err != nil {
			panic(err)
		}
	}
	n, err := rc.Exists(ctx, keys...).Result()
	if err != nil || int(n) != expected {
		panic(fmt.Sprintf("cache state: %d keys expected %d: %v", n, expected, err))
	}
}

func verifyUpload(rc *redis.Client, kind string) {
	for _, id := range []int{1, 512, 513, 514} {
		var first []byte
		for _, target := range targets {
			uploadCacheState(rc, kind, id, id, true, 0)
			for attempt := 0; attempt < 2; attempt++ {
				req := request(target, "public-"+kind, 0)
				req.URL.Path = fmt.Sprintf("/api/public/%s/%s/%d", uploadRegion(), kind, id)
				resp, err := client.Do(req)
				if err != nil {
					panic(err)
				}
				wire, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil {
					panic(err)
				}
				raw := wire
				if id <= 512 {
					if resp.StatusCode != 200 || resp.Header.Get("Content-Encoding") != "gzip" {
						panic(fmt.Sprintf("%s %s: status %d %.100s", target, kind, resp.StatusCode, wire))
					}
					gz, err := gzip.NewReader(bytes.NewReader(wire))
					if err != nil {
						panic(err)
					}
					raw, err = io.ReadAll(gz)
					gz.Close()
					if err != nil {
						panic(err)
					}
					uploadCacheState(rc, kind, id, id, false, 4)
					if id == 1 && attempt == 0 {
						fmt.Fprintf(os.Stderr, "%s %s JSON=%d gzip=%d\n", target, kind, len(raw), len(wire))
					}
					var doc struct {
						Cards   []json.RawMessage `json:"userCards"`
						Updated struct {
							Records []json.RawMessage `json:"userMysekaiMusicRecords"`
						} `json:"updatedResources"`
						Stamp int64 `json:"upload_time"`
					}
					if transforms {
						verifyTransform(raw, kind, id)
					} else if err := json.Unmarshal(raw, &doc); err != nil || doc.Stamp != 1700000000 || (kind == "suite" && len(doc.Cards) != 2048) || (kind == "mysekai" && len(doc.Updated.Records) != 1024) {
						panic("wrong fixture")
					}
				} else if resp.StatusCode != 404 {
					panic("private or missing binding returned data")
				}
				if first == nil {
					first = raw
				} else if !bytes.Equal(first, raw) && !(transforms && sameJSON(first, raw)) {
					panic(fmt.Sprintf("response mismatch %s %s account %d", kind, target, id))
				}
			}
		}
	}
}

func runUploadBenchmark() {
	if transforms {
		schema, err := os.ReadFile("data/suite_user_cn_6.4.0.avsc")
		if err != nil {
			panic(err)
		}
		schemaSuffix = fmt.Sprintf(":harvest=%x-1", sha256.Sum256(schema))
	}
	var stageFile *os.File
	if path := os.Getenv("BENCH_STAGE_CSV"); path != "" {
		if !transforms {
			panic("stage timing requires transform fixtures")
		}
		f, err := os.Create(path)
		if err != nil {
			panic(err)
		}
		defer f.Close()
		stageFile = f
		fmt.Fprintln(f, "scenario,concurrency,target,round,id,e2e,db,transform,gzip,write,server,other_busy,db_overlap,write_overlap")
	}
	targets = []string{"go", "pgx-cache", "pgx-no-cache", "python"}
	ports["pgx-cache"] = 38083
	ports["pgx-no-cache"] = 38084
	rc := redis.NewClient(&redis.Options{Addr: "127.0.0.1:36379"})
	defer rc.Close()
	for _, kind := range []string{"suite", "mysekai"} {
		verifyUpload(rc, kind)
	}
	fmt.Println("scenario,concurrency,target,round,n,p50_ms,p95_ms,p99_ms")
	levels := []int{1, 8}
	if os.Getenv("BENCH_C8_ONLY") == "1" {
		levels = []int{8}
	}
	for _, c := range levels {
		for _, kind := range []string{"suite", "mysekai"} {
			for _, state := range []string{"hit", "miss"} {
				if transforms && state == "hit" {
					continue
				}
				scenario := strings.Join([]string{"public", kind, state}, "-")
				if transforms {
					scenario += "-transform"
				}
				agg := map[string][]int64{}
				for _, t := range targets {
					run(t, scenario, c, 200)
				}
				for round := 0; round < 8; round++ {
					for j := range targets {
						t := targets[(round+j)%len(targets)]
						uploadCacheState(rc, kind, 1, uploadUsers, true, 0)
						if state == "hit" {
							run(t, scenario, c, uploadUsers)
							uploadCacheState(rc, kind, 1, uploadUsers, false, 4*uploadUsers)
						}
						var headers []string
						if stageFile != nil {
							headers = make([]string, uploadUsers)
						}
						v := runSample(t, scenario, c, uploadUsers, headers)
						for i, h := range headers {
							if len(strings.Split(h, ",")) != 8 {
								panic("missing stage samples for " + t)
							}
							if _, err := fmt.Fprintf(stageFile, "%s,%d,%s,%d,%d,%d,%s\n", kind, c, t, round+1, i+1, v[i], h); err != nil {
								panic(err)
							}
						}
						uploadCacheState(rc, kind, 1, uploadUsers, false, 4*uploadUsers)
						agg[t] = append(agg[t], v...)
						report(scenario, c, t, fmt.Sprint(round+1), v)
					}
				}
				for _, t := range targets {
					report(scenario, c, t, "all", agg[t])
				}
			}
		}
	}
}

func sameJSON(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}
func verifyTransform(raw []byte, kind string, id int) {
	var doc struct {
		Stamp int `json:"upload_time"`
		Rows  []struct {
			MusicId, Score int
			Difficulty     string
		} `json:"userMusicResults"`
		Updated struct {
			Maps []struct {
				Site     int `json:"mysekaiSiteId"`
				Fixtures []struct {
					Id                   int `json:"mysekaiSiteHarvestFixtureId"`
					PositionX, PositionZ int
				} `json:"userMysekaiSiteHarvestFixtures"`
				Drops []struct {
					ResourceId, Seq int
					ResourceType    string
				} `json:"userMysekaiSiteHarvestResourceDrops"`
			} `json:"userMysekaiHarvestMaps"`
		} `json:"updatedResources"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || doc.Stamp != 1700000000 {
		panic("bad transformed document")
	}
	if kind == "suite" {
		if len(doc.Rows) != 2048 {
			panic("missing compact expansion")
		}
		for i, r := range doc.Rows {
			n := i + 1
			if r.MusicId != n || r.Score != 100000+id+n || r.Difficulty != []string{"easy", "hard"}[(id+n)%2] {
				panic("wrong compact expansion")
			}
		}
	} else {
		if len(doc.Updated.Maps) != 8 {
			panic("missing restored maps")
		}
		for i, m := range doc.Updated.Maps {
			if m.Site != i+1 || len(m.Fixtures) != 32 || len(m.Drops) != 32 {
				panic("bad map shape")
			}
			for j, f := range m.Fixtures {
				d := m.Drops[j]
				if f.Id != j+1 || f.PositionX != i+1 || f.PositionZ != j+1 || d.ResourceId != id+j+1 || d.Seq != j+1 || d.ResourceType != "material" {
					panic("bad positional restoration")
				}
			}
		}
	}
}
