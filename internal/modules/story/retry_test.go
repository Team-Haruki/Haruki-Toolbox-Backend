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
	s.tr.llm.worked = s.tr.llm.worked.Add(-d)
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

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type writer func([]byte) (int, error)

func (f writer) Write(p []byte) (int, error) { return f(p) }

func TestOutageStopsAWorkerThatIsStillLoadingItsScenario(t *testing.T) {
	llm := newFlakyLLM(t)
	s, db, _ := newRetryService(t, llm, 2)
	llm.answer(http.StatusServiceUnavailable, "")
	ended := make(chan struct{})
	s.logger = harukiLogger.NewLogger("StoryTest", "DEBUG", writer(func(p []byte) (int, error) {
		if bytes.Contains(p, []byte("[ERROR]")) {
			close(ended)
		}
		return len(p), nil
	}))
	s.fetch.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/sp_05_01.json") {
			select {
			case <-ended:
			case <-time.After(5 * time.Second):
				t.Error("the run was not ended by the other worker")
			}
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	s.translateRun(t.Context())
	if n := llm.calls.Load(); n != 1 || storyRows(t, db) != "" {
		t.Fatalf("%d requests, rows %q", n, storyRows(t, db))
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
	if rows := storyRows(t, db); rows != "event_02_01:done:1 event_02_02:done:1 sp_05_01:done:1" {
		t.Fatalf("rows after the first run of the working service = %s", rows)
	}
	s.translateRun(t.Context())
	if len(s.stops) != 0 {
		t.Fatalf("translated episodes are still remembered: %v", s.stops)
	}
}

// One outage may last for days and meet an episode that ended a run before.
func TestLongOutageCountsOnceForAnEpisodeStoppedBefore(t *testing.T) {
	llm := newFlakyLLM(t)
	s, db, _ := newRetryService(t, llm, 1)
	s.stops["event_02_01"] = runStop{count: 1, at: time.Now().Add(-time.Hour), worked: true}
	llm.answer(http.StatusPaymentRequired, "")
	for range 4 * maxFailedAttempts { // the three episodes take turns
		s.translateRun(t.Context())
		passTime(s, failedRetryAfter)
	}
	if first, second := s.stops["event_02_01"], s.stops["event_02_02"]; first.count != 2 || second.count != 1 {
		t.Fatalf("one outage counted more than once: %v", s.stops)
	}
	llm.recover()
	s.translateRun(t.Context())
	if rows := storyRows(t, db); rows != "event_02_01:done:1 event_02_02:done:1 sp_05_01:done:1" {
		t.Fatalf("rows after the outage = %s", rows)
	}
}

// Without a limit one run takes the whole backlog, so an episode that met an
// outage must get its place back within the run.
func TestStoppedEpisodeReturnsWithinTheRun(t *testing.T) {
	llm := newFlakyLLM(t)
	s, db, _ := newBacklogService(t, llm, 1, 12, 2)
	llm.answer(http.StatusServiceUnavailable, "")
	s.translateRun(t.Context())
	llm.recover()
	s.translateRun(t.Context())
	var order []string
	for _, r := range db.StoryTranslation.Query().Order(storytranslation.ByID()).AllX(t.Context()) {
		order = append(order, r.ScenarioID)
	}
	if len(order) != 15 || strings.Join(order[:3], " ") != "event_02_02 event_02_01 sp_05_01" {
		t.Fatalf("order after the outage = %v", order)
	}
}

// A quota can be smaller than one run. What it allows goes to the newest first.
func TestSmallQuotaDoesNotKeepTheNewestEpisodeBack(t *testing.T) {
	llm := newFlakyLLM(t)
	s, db, _ := newBacklogService(t, llm, 1, 12, 0)
	var quota atomic.Int32
	refuse := func(w http.ResponseWriter, _ string) bool {
		if quota.Add(-1) >= 0 {
			return false
		}
		http.Error(w, "quota", http.StatusTooManyRequests)
		return true
	}
	llm.refuse.Store(&refuse)
	s.translateRun(t.Context())
	quota.Store(2)
	s.translateRun(t.Context())
	s.translateRun(t.Context())
	if rows := storyRows(t, db); rows != "event_02_01:done:1 event_02_02:done:1" {
		t.Fatalf("rows after the first quota = %s", rows)
	}
	for id, stop := range s.stops {
		if stop.count > 1 {
			t.Fatalf("%s counts as refused: %+v", id, stop)
		}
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
	// It ends the first run and, back at its place, the second one. From then
	// on it comes behind the backlog, also when its wait is over.
	for run, want := range []int{0, 1, 4, 7, 10} {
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

// A suspect starts when everything else is done, also with idle workers.
func TestSuspectDoesNotCutTheOthersShort(t *testing.T) {
	llm := newFlakyLLM(t)
	s, db, _ := newRetryService(t, llm, 3)
	s.stops["sp_05_01"] = runStop{count: 2, at: time.Now().Add(-failedRetryAfter)}
	refuse := func(w http.ResponseWriter, body string) bool {
		if strings.Contains(body, "スペシャル") {
			http.Error(w, "refused", http.StatusForbidden)
			return true
		}
		time.Sleep(30 * time.Millisecond)
		return false
	}
	llm.refuse.Store(&refuse)
	s.translateRun(t.Context())
	if rows := storyRows(t, db); rows != "event_02_01:done:1 event_02_02:done:1" || s.stops["sp_05_01"].count != 3 {
		t.Fatalf("rows = %s, stops = %v", rows, s.stops)
	}
}

// The run in which the suspect gets its turn shows that the service works.
func TestSuspectThatEndsAWorkingRunIsNotExcusedAgain(t *testing.T) {
	llm := newFlakyLLM(t)
	s, db, _ := newRetryService(t, llm, 1)
	s.stops["event_02_01"] = runStop{count: 1, at: time.Now().Add(-failedRetryAfter)}
	llm.answer(http.StatusForbidden, "ようこそ")
	s.translateRun(t.Context())
	if stop, rows := s.stops["event_02_01"], storyRows(t, db); stop.count != 2 || rows != "event_02_02:done:1" {
		t.Fatalf("stop = %+v, rows = %s", stop, rows)
	}
	llm.calls.Store(0)
	s.translateRun(t.Context())
	if rows := storyRows(t, db); llm.calls.Load() != 1 || rows != "event_02_02:done:1 sp_05_01:done:1" {
		t.Fatalf("%d requests, rows = %s", llm.calls.Load(), rows)
	}
}

func TestSuspectsTakeTurns(t *testing.T) {
	now := time.Now()
	stops := runStops{"a": {count: 2, at: now}, "b": {count: 1, at: now.Add(-time.Hour)}, "c": {count: 1, at: now, worked: true}}
	others, suspects := stops.split([]*Episode{{ScenarioID: "a"}, {ScenarioID: "b"}, {ScenarioID: "c"}, {ScenarioID: "d"}})
	var got []string
	for _, ep := range append(others, suspects...) {
		got = append(got, ep.ScenarioID)
	}
	if len(suspects) != 2 || strings.Join(got, " ") != "c d b a" {
		t.Fatalf("order = %v with %d suspects", got, len(suspects))
	}
}

func TestRunStopsTellAnOutageFromARefusedText(t *testing.T) {
	stops := runStops{}
	now := time.Now().Add(-time.Hour)
	later := func() time.Time { now = now.Add(time.Second); return now }
	stops.serviceWorked(later())
	for range 10 { // a long outage with a single episode left
		stops.add("a", later())
	}
	if stops["a"].count != 1 || !stops.waiting("a") || stops.waiting("b") {
		t.Fatalf("one outage counted more than once: %v", stops)
	}
	stops.serviceWorked(now.Add(-time.Millisecond)) // sent before the failure
	if !stops.waiting("a") {
		t.Fatal("a reply from before the outage ended the wait")
	}
	stops.serviceWorked(later())
	if stops.suspect("a") || stops.waiting("a") {
		t.Fatal("the episode still waits although the outage is over")
	}
	for range maxFailedAttempts - 1 {
		stops.add("a", later())
		stops.serviceWorked(later())
		if !stops.suspect("a") || !stops.waiting("a") {
			t.Fatalf("a refused text is sent again at once: %v", stops)
		}
	}
	stop := stops["a"]
	stop.at = time.Now().Add(-exhaustedRetryAfter + time.Hour)
	stops["a"] = stop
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

func TestManualTranslationEndsTheWaitAfterAnOutage(t *testing.T) {
	llm := newFlakyLLM(t)
	s, db, _ := newRetryService(t, llm, 1)
	llm.answer(http.StatusServiceUnavailable, "")
	for range 3 {
		s.translateRun(t.Context()) // each episode ends one run
	}
	llm.recover()
	s.translateRun(t.Context())
	if rows := storyRows(t, db); rows != "" {
		t.Fatalf("the episodes did not wait: %s", rows)
	}
	s.translateQueuedEpisode(t.Context(), "event_02_01")
	s.translateRun(t.Context())
	if rows := storyRows(t, db); rows != "event_02_01:done:1 event_02_02:done:1 sp_05_01:done:1" {
		t.Fatalf("rows after a manual translation = %s", rows)
	}
}

// A reply that was under way when an outage began does not prove its end.
func TestServiceWorkedWhenTheRequestWasSent(t *testing.T) {
	llm := newFlakyLLM(t)
	s, _, _ := newRetryService(t, llm, 1)
	arrived := make(chan time.Time, 1)
	pass := func(http.ResponseWriter, string) bool {
		arrived <- time.Now()
		return false
	}
	llm.refuse.Store(&pass)
	if _, err := s.refreshCatalog(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.translateQueuedEpisode(t.Context(), "sp_05_01")
	if worked := s.tr.llm.workedAt(); worked.IsZero() || !worked.Before(<-arrived) {
		t.Fatalf("worked at %v", worked)
	}
}

func TestEpisodeWithoutWordsIsNoProofThatTheServiceWorks(t *testing.T) {
	llm := newFlakyLLM(t)
	s, _, _ := newRetryService(t, llm, 1)
	res, err := s.tr.translate(t.Context(), &Scenario{}, promptContext{Episode: &Episode{}})
	if err != nil || res == nil || !s.tr.llm.workedAt().IsZero() {
		t.Fatalf("translation = %v, %v, worked at %v", res, err, s.tr.llm.workedAt())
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
