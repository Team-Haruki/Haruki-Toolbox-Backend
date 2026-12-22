package story

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/storytranslation"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

// flakyLLM is recordingLLM behind a switch: while refuse is set, it answers
// every request whose body it matches.
type flakyLLM struct {
	url    string
	calls  atomic.Int32
	refuse atomic.Pointer[func(w http.ResponseWriter, body string) bool]
}

func newFlakyLLM(t *testing.T) *flakyLLM {
	t.Helper()
	good, _ := recordingLLM(t, "")
	target, err := url.Parse(good.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	f := &flakyLLM{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		if refuse := f.refuse.Load(); refuse != nil && (*refuse)(w, string(body)) {
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

// answer makes the LLM answer requests that contain text ("" for all) with
// an HTTP status; status 0 closes the connection.
func (f *flakyLLM) answer(status int, text string) {
	refuse := func(w http.ResponseWriter, body string) bool {
		if !strings.Contains(body, text) {
			return false
		}
		if status == 0 {
			panic(http.ErrAbortHandler)
		}
		http.Error(w, "refused", status)
		return true
	}
	f.refuse.Store(&refuse)
}

func (f *flakyLLM) recover() { f.refuse.Store(nil) }

func newRetryService(t *testing.T, llm *flakyLLM, workers int) (*Service, *postgresql.Client, *bytes.Buffer) {
	t.Helper()
	return newBacklogService(t, llm, workers, 0, 0)
}

// newBacklogService adds special stories to the fixture: old_00, old_01, ...
// come after its other episodes, new_00, new_01, ... come first but have no
// scenario file yet.
func newBacklogService(t *testing.T, llm *flakyLLM, workers, old, unexported int) (*Service, *postgresql.Client, *bytes.Buffer) {
	t.Helper()
	masters, assets := sekaiFixture()
	add := func(id int, name string, startAt int64) {
		masters["jp"]["specialStories"] = append(masters["jp"]["specialStories"].([]map[string]any), map[string]any{
			"id": id, "title": name, "assetbundleName": name, "startAt": startAt,
			"episodes": []map[string]any{{"episodeNo": 1, "title": name, "assetbundleName": name, "scenarioId": name}},
		})
	}
	for i := range old {
		name := fmt.Sprintf("old_%02d", i)
		add(100+i, name, past-10-int64(i))
		assets["jp-assets/startapp/scenario/special/"+name+"/"+name+".json"] = talk([2]string{"ミク", name})
	}
	for i := range unexported {
		add(500+i, fmt.Sprintf("new_%02d", i), past+10+int64(i))
	}
	db := newStoryDB(t)
	cfg := testConfig(serveSekai(t, masters, assets).URL, llm.url)
	cfg.Translation.Concurrency = workers
	var log bytes.Buffer
	s, err := New(cfg, db, harukiLogger.NewLogger("StoryTest", "DEBUG", &log))
	if err != nil {
		t.Fatal(err)
	}
	s.tr.llm.retries = 0
	return s, db, &log
}

// storyRows lists the stored rows as "<scenario>:<status>:<attempts>".
func storyRows(t *testing.T, db *postgresql.Client) string {
	t.Helper()
	var out []string
	for _, r := range db.StoryTranslation.Query().Order(storytranslation.ByScenarioID()).AllX(t.Context()) {
		out = append(out, fmt.Sprintf("%s:%s:%d", r.ScenarioID, r.Status, r.Attempts))
	}
	return strings.Join(out, " ")
}

// passTime lets the time d pass for the episodes at which a run ended.
func passTime(s *Service, d time.Duration) {
	for id, stop := range s.stops {
		stop.at = stop.at.Add(-d)
		s.stops[id] = stop
	}
}

func TestOutageStopsTheRunWithoutCountingAttempts(t *testing.T) {
	for _, status := range []int{0, 401, 402, 403, 404, 429, 500, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			llm := newFlakyLLM(t)
			s, db, log := newRetryService(t, llm, 1)
			// an episode that failed on its own account before
			db.StoryTranslation.Create().SetScenarioID("sp_05_01").SetLang(TranslationLang).
				SetStatus(storytranslation.StatusFailed).SetAttempts(maxFailedAttempts - 1).
				SetUpdatedAt(time.Now().Add(-failedRetryAfter)).ExecX(t.Context())

			llm.answer(status, "")
			for run := range 3 { // each of the three pending episodes once
				llm.calls.Store(0)
				log.Reset()
				s.translateRun(t.Context())
				if n := llm.calls.Load(); n != 1 {
					t.Fatalf("run %d sent %d requests during the outage, want 1", run, n)
				}
				if n := strings.Count(log.String(), "[ERROR]"); n != 1 || strings.Contains(log.String(), "[WARN") {
					t.Fatalf("run %d logged %d errors, want one line:\n%s", run, n, log)
				}
			}
			if rows := storyRows(t, db); rows != fmt.Sprintf("sp_05_01:failed:%d", maxFailedAttempts-1) {
				t.Fatalf("the outage changed the rows: %s", rows)
			}

			llm.recover()
			passTime(s, failedRetryAfter)
			s.translateRun(t.Context())
			if rows := storyRows(t, db); rows != fmt.Sprintf("event_02_01:done:1 event_02_02:done:1 sp_05_01:done:%d", maxFailedAttempts) {
				t.Fatalf("rows after the outage: %s", rows)
			}
		})
	}
}

func TestOutageMetByParallelSeriesIsLoggedOnce(t *testing.T) {
	llm := newFlakyLLM(t)
	s, db, log := newRetryService(t, llm, 3)
	// both series are in flight before the first answer
	inFlight := make(chan struct{}, 2)
	release := make(chan struct{})
	refuse := func(w http.ResponseWriter, _ string) bool {
		inFlight <- struct{}{}
		<-release
		http.Error(w, "refused", http.StatusServiceUnavailable)
		return true
	}
	llm.refuse.Store(&refuse)
	go func() {
		defer close(release)
		for range 2 {
			select {
			case <-inFlight:
			case <-time.After(5 * time.Second):
				t.Error("the series did not run in parallel")
				return
			}
		}
	}()
	s.translateRun(t.Context())
	if n := strings.Count(log.String(), "[ERROR]"); n != 1 || llm.calls.Load() != 2 || storyRows(t, db) != "" {
		t.Fatalf("%d errors, %d requests, rows %q:\n%s", n, llm.calls.Load(), storyRows(t, db), log)
	}
}

func TestTextFailureIsCountedAndTheRunGoesOn(t *testing.T) {
	llm := newFlakyLLM(t)
	s, db, log := newRetryService(t, llm, 1)
	llm.answer(http.StatusBadRequest, "ようこそ") // in the first episode
	s.translateRun(t.Context())
	if rows := storyRows(t, db); rows != "event_02_01:failed:1 event_02_02:done:1 sp_05_01:done:1" {
		t.Fatalf("rows = %s", rows)
	}
	if strings.Contains(log.String(), "[ERROR]") {
		t.Fatalf("one text's failure was reported as an outage:\n%s", log)
	}
}

// One short outage must not cost the newest story its place in a backlog.
func TestStoppedEpisodeReturnsToItsPlaceAfterTheOutage(t *testing.T) {
	llm := newFlakyLLM(t)
	s, db, _ := newBacklogService(t, llm, 1, 12, 0)
	s.cfg.Translation.MaxEpisodesPerRun = 3
	llm.answer(http.StatusServiceUnavailable, "")
	s.translateRun(t.Context()) // ends at event_02_01
	s.translateRun(t.Context()) // ends at event_02_02
	if rows := storyRows(t, db); rows != "" {
		t.Fatalf("rows during the outage = %s", rows)
	}
	llm.recover()
	s.translateRun(t.Context())
	if rows := storyRows(t, db); rows != "old_00:done:1 old_01:done:1 sp_05_01:done:1" {
		t.Fatalf("rows after the first run of the working service = %s", rows)
	}
	s.translateRun(t.Context())
	if rows := storyRows(t, db); !strings.HasPrefix(rows, "event_02_01:done:1 event_02_02:done:1 old_00:done:1 old_01:done:1 old_02:done:1 ") {
		t.Fatalf("the episodes that met the outage did not come first: %s", rows)
	}
	s.translateRun(t.Context())
	if len(s.stops) != 0 {
		t.Fatalf("translated episodes are still remembered: %v", s.stops)
	}
}

// Some gateways refuse one text with a 403 or a 5xx.
func TestEpisodeThatLooksLikeAnOutageDoesNotBlockTheOthers(t *testing.T) {
	llm := newFlakyLLM(t)
	s, db, log := newBacklogService(t, llm, 1, 12, 0)
	s.cfg.Translation.MaxEpisodesPerRun = 3
	llm.answer(http.StatusForbidden, "ようこそ") // in event_02_01
	done := func() int {
		return db.StoryTranslation.Query().Where(storytranslation.StatusEQ(storytranslation.StatusDone)).CountX(t.Context())
	}
	// It ends the first run and, back at its place, the third one. From then on
	// it comes behind the backlog, also when its wait is over.
	for run, want := range []int{0, 3, 3, 6, 9} {
		s.translateRun(t.Context())
		if n := done(); n != want {
			t.Fatalf("%d episodes done after run %d, want %d (%s)", n, run+1, want, storyRows(t, db))
		}
	}
	passTime(s, failedRetryAfter)
	log.Reset()
	s.translateRun(t.Context())
	s.translateRun(t.Context())
	if n := done(); n != 14 || strings.Count(log.String(), "[ERROR]") != 1 {
		t.Fatalf("%d episodes done after the wait, want all other 14:\n%s", n, log)
	}

	llm.calls.Store(0)
	s.translateRun(t.Context())
	if n := llm.calls.Load(); n != 0 {
		t.Fatalf("the episode was sent again at once (%d requests)", n)
	}
	llm.recover()
	passTime(s, failedRetryAfter)
	s.translateRun(t.Context())
	if n := done(); n != 15 {
		t.Fatalf("rows after the recovery = %s", storyRows(t, db))
	}
}

// A suspect must not come to the front with the rest of its series.
func TestSuspectIsTriedAfterItsSeriesAndAllOthers(t *testing.T) {
	llm := newFlakyLLM(t)
	s, db, _ := newRetryService(t, llm, 1)
	s.stops["event_02_01"] = runStop{count: 2, at: time.Now().Add(-failedRetryAfter)}
	llm.answer(http.StatusForbidden, "ようこそ")
	s.translateRun(t.Context())
	if rows := storyRows(t, db); rows != "event_02_02:done:1 sp_05_01:done:1" || s.stops["event_02_01"].count != 3 {
		t.Fatalf("rows = %s, stops = %v", rows, s.stops)
	}
}

func TestRunStopsTellAnOutageFromARefusedText(t *testing.T) {
	stops := runStops{}
	for range 10 { // a long outage with a single episode left
		stops.add("a")
	}
	if stops["a"].count != 1 || !stops.waiting("a") || stops.waiting("b") {
		t.Fatalf("one outage counted more than once: %v", stops)
	}
	stops.serviceWorked()
	if stops.suspect("a") || stops.waiting("a") {
		t.Fatal("the episode still waits although the outage is over")
	}
	for range maxFailedAttempts - 1 {
		stops.add("a")
		stops.serviceWorked()
		if !stops.suspect("a") || !stops.waiting("a") {
			t.Fatalf("a refused text is sent again at once: %v", stops)
		}
	}
	passTime(&Service{stops: stops}, exhaustedRetryAfter-time.Hour)
	if !stops.waiting("a") {
		t.Fatal("the wait does not grow like that of a failed episode")
	}
}

func TestEpisodesWithoutAFileTakeNoPlaceInARun(t *testing.T) {
	llm := newFlakyLLM(t)
	s, db, _ := newBacklogService(t, llm, 1, 3, 5)
	s.cfg.Translation.MaxEpisodesPerRun = 2
	s.translateRun(t.Context())
	if rows := storyRows(t, db); rows != "event_02_01:done:1 event_02_02:done:1" {
		t.Fatalf("rows after the first run = %s", rows)
	}
	s.translateRun(t.Context())
	if rows := storyRows(t, db); rows != "event_02_01:done:1 event_02_02:done:1 old_00:done:1 sp_05_01:done:1" {
		t.Fatalf("rows after the second run = %s", rows)
	}
}

func TestParallelWorkersKeepTheLimitOfARun(t *testing.T) {
	llm := newFlakyLLM(t)
	s, db, _ := newBacklogService(t, llm, 4, 6, 0)
	s.cfg.Translation.MaxEpisodesPerRun = 2
	for run := 1; run <= 3; run++ {
		s.translateRun(t.Context())
		if n := db.StoryTranslation.Query().CountX(t.Context()); n != 2*run || int(llm.calls.Load()) != n {
			t.Fatalf("%d episodes and %d requests after run %d, want %d", n, llm.calls.Load(), run, 2*run)
		}
	}
}

// After an outage an admin can start an episode that has no row and waits.
func TestRetranslateQueuesAnEpisodeWithoutARowOnce(t *testing.T) {
	llm := newFlakyLLM(t)
	s, db, log := newBacklogService(t, llm, 1, 0, 1)
	llm.answer(http.StatusServiceUnavailable, "")
	s.translateRun(t.Context())
	llm.recover()
	if !s.stops.waiting("event_02_01") || storyRows(t, db) != "" {
		t.Fatalf("stops = %v, rows = %s", s.stops, storyRows(t, db))
	}

	app := fiber.New()
	app.Post("/:scenario_id", s.handleRetranslate)
	post := func(id string) int {
		resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/"+id, nil))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	for range maxPendingRetranslations + 1 {
		if code := post("event_02_01"); code != http.StatusOK {
			t.Fatalf("retranslate = %d", code)
		}
	}
	if code := post("event_01_01"); code != http.StatusNotFound { // official text exists
		t.Fatalf("retranslate of a CN episode = %d", code)
	}
	if n := len(s.retranslate); n != 1 {
		t.Fatalf("%d episodes queued, want 1", n)
	}
	for len(s.retranslate) < cap(s.retranslate) {
		s.retranslate <- "other"
	}
	if queued, other := post("event_02_01"), post("event_02_02"); queued != http.StatusOK || other != http.StatusServiceUnavailable {
		t.Fatalf("with a full queue: %d for the queued episode, %d for another", queued, other)
	}
	s.translateQueuedEpisode(t.Context(), <-s.retranslate)
	if rows := storyRows(t, db); rows != "event_02_01:done:1" {
		t.Fatalf("rows = %s", rows)
	}
	for len(s.retranslate) > 0 {
		<-s.retranslate
	}
	if code := post("event_02_01"); code != http.StatusOK || len(s.retranslate) != 1 || storyRows(t, db) != "" {
		t.Fatalf("the episode was not queued again: %d, %d queued", code, len(s.retranslate))
	}

	log.Reset()
	s.translateQueuedEpisode(t.Context(), "new_00")
	if !strings.Contains(log.String(), "not exported yet") {
		t.Fatalf("no reason logged:\n%s", log)
	}
}

func TestExhaustedEpisodeIsTriedAgainAfterALongWait(t *testing.T) {
	llm := newFlakyLLM(t)
	s, db, _ := newRetryService(t, llm, 1)
	ctx := t.Context()
	add := func(id string, status storytranslation.Status, attempts int, age time.Duration) {
		db.StoryTranslation.Create().SetScenarioID(id).SetLang(TranslationLang).SetStatus(status).
			SetAttempts(attempts).SetUpdatedAt(time.Now().Add(-age)).ExecX(ctx)
	}
	add("event_02_01", storytranslation.StatusDone, 1, 0)
	add("event_02_02", storytranslation.StatusFailed, maxFailedAttempts, exhaustedRetryAfter-time.Hour)
	add("sp_05_01", storytranslation.StatusFailed, maxFailedAttempts, exhaustedRetryAfter)

	app := fiber.New()
	RegisterRoutes(&harukiAPIHelper.HarukiToolboxRouterHelpers{Router: app}, s)
	answer := func(id string) string {
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, routePrefix+"/translations/"+id, nil))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body struct {
			Status string `json:"status"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return fmt.Sprint(resp.StatusCode, " ", body.Status)
	}

	llm.answer(http.StatusBadRequest, "")
	s.translateRun(ctx)
	if n := llm.calls.Load(); n != 1 {
		t.Fatalf("%d requests, want only the episode whose wait is over", n)
	}
	if rows := storyRows(t, db); rows != "event_02_01:done:1 event_02_02:failed:5 sp_05_01:failed:6" {
		t.Fatalf("rows = %s", rows)
	}
	if got := answer("sp_05_01"); got != "404 failed" {
		t.Fatalf("exhausted episode = %s", got)
	}

	llm.recover()
	s.translateRun(ctx)
	if n := llm.calls.Load(); n != 1 {
		t.Fatalf("an exhausted episode was sent again before its wait was over (%d requests)", n)
	}
	db.StoryTranslation.Update().Where(storytranslation.StatusEQ(storytranslation.StatusFailed)).
		SetUpdatedAt(time.Now().Add(-exhaustedRetryAfter)).ExecX(ctx)
	s.translateRun(ctx)
	if n := db.StoryTranslation.Query().Where(storytranslation.StatusEQ(storytranslation.StatusDone)).CountX(ctx); n != 3 {
		t.Fatalf("%d episodes done after the wait, want 3 (%s)", n, storyRows(t, db))
	}
	if got := answer("sp_05_01"); got != "200 " {
		t.Fatalf("recovered episode = %s", got)
	}
}

func TestStoredErrorIsCutBetweenCharacters(t *testing.T) {
	long := strings.Repeat("a", maxStoredError-1)
	for _, tc := range []struct{ name, message, want string }{
		{"short", "模型拒绝了这段文本", "模型拒绝了这段文本"},
		{"character across the limit", long + "翻译", long},
		{"character before the limit", long[2:] + "翻译", long[2:] + "翻"},
		{"already cut elsewhere", "llm HTTP 400: 翻译"[:len("llm HTTP 400: 翻译")-1] + "\x00", "llm HTTP 400: 翻"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newStoryDB(t)
			s := &Service{db: db}
			cause := errors.New(tc.message)
			if err := s.saveFailure(t.Context(), "episode", cause); err != cause {
				t.Fatalf("saveFailure = %v", err)
			}
			got := db.StoryTranslation.Query().OnlyX(t.Context()).Error
			if got != tc.want || !utf8.ValidString(got) {
				t.Fatalf("stored %d bytes ending in %q, want %d", len(got), got[max(0, len(got)-12):], len(tc.want))
			}
		})
	}
}

func TestLLMTellsServiceFailuresFromTextFailures(t *testing.T) {
	stream := func(body string) func(http.ResponseWriter, string) bool {
		return func(w http.ResponseWriter, _ string) bool {
			_, _ = io.WriteString(w, body)
			return true
		}
	}
	status := func(code int) func(http.ResponseWriter, string) bool {
		return func(w http.ResponseWriter, _ string) bool {
			w.WriteHeader(code)
			return true
		}
	}
	started := func(w http.ResponseWriter) {
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n")
		_ = http.NewResponseController(w).Flush()
	}
	for _, tc := range []struct {
		name    string
		reply   func(http.ResponseWriter, string) bool
		timeout time.Duration
		isDown  bool
	}{
		{"content refused", status(400), time.Minute, false},
		{"text too long", status(413), time.Minute, false},
		{"unprocessable", status(422), time.Minute, false},
		{"no reply text", stream("data: [DONE]\n\n"), time.Minute, false},
		{"error in the stream", stream("data: {\"error\":{\"message\":\"blocked\"}}\n\n"), time.Minute, false},
		{"reply takes too long", func(w http.ResponseWriter, _ string) bool {
			started(w)
			time.Sleep(1200 * time.Millisecond)
			return true
		}, time.Second, false},
		{"connection lost in the stream", func(w http.ResponseWriter, _ string) bool {
			started(w)
			panic(http.ErrAbortHandler)
		}, time.Minute, true},
		{"no answer", func(http.ResponseWriter, string) bool {
			time.Sleep(200 * time.Millisecond)
			return true
		}, 50 * time.Millisecond, true},
		{"gateway timeout", status(504), time.Minute, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			llm := newFlakyLLM(t)
			llm.refuse.Store(&tc.reply)
			client := &llmClient{baseURL: llm.url, model: "m", timeout: tc.timeout, client: &http.Client{}}
			_, _, err := client.complete(t.Context(), "system", "user")
			var down errServiceDown
			if err == nil || err.Error() == "" || errors.As(err, &down) != tc.isDown {
				t.Fatalf("service down = %t, want %t: %v", !tc.isDown, tc.isDown, err)
			}
		})
	}
	t.Run("bad base URL", func(t *testing.T) {
		client := &llmClient{baseURL: "http://bad host", client: &http.Client{}, timeout: time.Second}
		_, _, err := client.complete(t.Context(), "system", "user")
		var down errServiceDown
		if !errors.As(err, &down) || down.Unwrap() == nil {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestShutdownIsNotAnOutage(t *testing.T) {
	llm := newFlakyLLM(t)
	s, db, log := newRetryService(t, llm, 1)
	ctx, cancel := context.WithCancel(t.Context())
	refuse := func(http.ResponseWriter, string) bool {
		cancel()
		time.Sleep(50 * time.Millisecond)
		return true
	}
	llm.refuse.Store(&refuse)
	s.translateRun(ctx)
	if strings.Contains(log.String(), "[ERROR]") || len(s.stops) != 0 || storyRows(t, db) != "" {
		t.Fatalf("stops %v, rows %q:\n%s", s.stops, storyRows(t, db), log)
	}
}
