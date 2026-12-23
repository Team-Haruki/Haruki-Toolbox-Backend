// Closed-loop LAN/loopback driver. Aborts on failed checks or non-200 timed responses.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

var targets = []string{"go", "python"}
var ports = map[string]int{"go": 38081, "python": 38082}
var client = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 16, DisableCompression: true}}

func request(target, scenario string, i int) *http.Request {
	n := i%512 + 1
	path := "/api/health"
	switch scenario {
	case "tickets", "cross-user", "forged", "tickets-empty":
		path = fmt.Sprintf("/api/user/u%d/tickets", n)
		if scenario == "tickets-empty" {
			path += "?status=closed"
		}
	case "frame", "frame-miss", "bad-token":
		if scenario == "frame-miss" {
			n += 512
		}
		path = fmt.Sprintf("/api/private/game-frame/jp/%d", n)
	}
	if strings.HasPrefix(scenario, "public-") {
		path = fmt.Sprintf("/api/public/%s/%s/%d", uploadRegion(), strings.Split(scenario, "-")[1], n)
	}
	req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d%s", ports[target], path), nil)
	if scenario == "cross-user" {
		i++
	}
	if strings.HasPrefix(scenario, "public-") {
		req.Header.Set("Accept-Encoding", "gzip")
	}
	req.Header.Set("X-Kratos-Identity-Id", fmt.Sprintf("identity-%d", i%512+1))
	req.Header.Set("X-Bench-Proxy", "local-fixture-only")
	req.Header.Set("X-Session-Id", "fixture-session")
	if scenario == "forged" {
		req.Header.Set("X-User-Id", "forged")
	}
	token := "local-fixture-only"
	if scenario == "bad-token" {
		token = "bad"
	}
	req.Header.Set("Authorization", token)
	req.Header.Set("User-Agent", "bench")
	return req
}
func verify(scenario string, i, want int) {
	var old []byte
	for _, t := range targets {
		resp, err := client.Do(request(t, scenario, i))
		if err != nil {
			panic(err)
		}
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != want {
			panic(fmt.Sprintf("%s %s %d %s", t, scenario, resp.StatusCode, raw))
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			panic(err)
		}
		if scenario == "health" {
			if obj["status"] != "ok" {
				panic("unhealthy")
			}
			delete(obj, "time")
		}
		if data, ok := obj["updatedData"].(map[string]any); ok {
			delete(data, "generatedAt")
			n := len(data["items"].([]any))
			if (scenario == "tickets" && n != 20) || (scenario == "tickets-empty" && n != 0) {
				panic("ticket fixture")
			}
		}
		if scenario == "frame" && obj["frame"] == nil {
			panic("expected selected frame")
		}
		if scenario == "frame-miss" && obj["frame"] != nil {
			panic("unexpected frame")
		}
		b, _ := json.Marshal(obj)
		if old != nil && !bytes.Equal(old, b) {
			panic(fmt.Sprintf("%s mismatch: %s != %s", scenario, old, b))
		}
		old = b
	}
}
func run(t, s string, c, n int) []int64 {
	return runSample(t, s, c, n, nil)
}
func runSample(t, s string, c, n int, stages []string) []int64 {
	v := make([]int64, n)
	var wg sync.WaitGroup
	for w := 0; w < c; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := w; i < n; i += c {
				req := request(t, s, i)
				ts := time.Now()
				res, e := client.Do(req)
				if e != nil {
					panic(e)
				}
				_, e = io.Copy(io.Discard, res.Body)
				res.Body.Close()
				v[i] = time.Since(ts).Nanoseconds()
				if stages != nil {
					stages[i] = res.Header.Get("X-Bench-Stages")
				}
				if e != nil || res.StatusCode != 200 {
					panic(fmt.Sprintf("%s %s: %v %d", t, s, e, res.StatusCode))
				}
			}
		}(w)
	}
	wg.Wait()
	return v
}
func main() {
	if os.Getenv("BENCH_UPLOAD_READ") == "1" {
		runUploadBenchmark()
		return
	}
	if value := os.Getenv("BENCH_PY_PORT"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil {
			panic(err)
		}
		ports["python"] = n
	}
	scenarios := []string{"health", "tickets", "tickets-empty", "frame", "frame-miss"}
	checks := append(slices.Clone(scenarios), "cross-user", "forged", "bad-token")
	if os.Getenv("BENCH_DRIVER_MATRIX") == "1" {
		targets = []string{"go", "pgx-cache", "pgx-no-cache", "python"}
		ports["pgx-cache"] = 38083
		ports["pgx-no-cache"] = 38084
		if os.Getenv("BENCH_PGX_EXEC") == "1" {
			targets[2] = "pgx-exec"
			ports["pgx-exec"] = 38085
		}
		scenarios = []string{"tickets", "tickets-empty"}
		checks = append(slices.Clone(scenarios), "cross-user", "forged")
	}
	for _, s := range checks {
		want := 200
		if s == "cross-user" || s == "forged" || s == "bad-token" {
			want = 401
		}
		for _, i := range []int{0, 128, 511} {
			verify(s, i, want)
		}
	}
	fmt.Fprintf(os.Stderr, "Parity OK: %d cases across %d implementations\n", 3*len(checks), len(targets))
	fmt.Println("scenario,concurrency,target,round,n,p50_ms,p95_ms,p99_ms")
	if os.Getenv("BENCH_TICKETS_ONLY") == "1" {
		scenarios = []string{"tickets"}
	}
	levels := []int{1, 8}
	if os.Getenv("BENCH_C8_ONLY") == "1" {
		levels = []int{8}
	}
	for _, c := range levels {
		for _, s := range scenarios {
			agg := map[string][]int64{}
			for _, t := range targets {
				run(t, s, c, 200)
			}
			for round := 0; round < 4; round++ {
				for j := range targets {
					t := targets[(round+j)%len(targets)]
					v := run(t, s, c, 1024)
					agg[t] = append(agg[t], v...)
					report(s, c, t, fmt.Sprint(round+1), v)
				}
			}
			for _, t := range targets {
				report(s, c, t, "all", agg[t])
			}
		}
	}
}
func report(s string, c int, t, r string, v []int64) {
	slices.Sort(v)
	q := func(p float64) float64 { return float64(v[int(math.Ceil(float64(len(v))*p))-1]) / 1e6 }
	fmt.Printf("%s,%d,%s,%s,%d,%.4f,%.4f,%.4f\n", s, c, t, r, len(v), q(.5), q(.95), q(.99))
}
