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
	db := newStoryDB(t)
	cfg := testConfig(fakeSekai(t).URL, llm.url)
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

const allStoriesDone = "event_02_01:done:1 event_02_02:done:1 sp_05_01:done:1"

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
			for id := range s.heldBack {
				s.heldBack[id] = time.Now().Add(-failedRetryAfter)
			}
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

// Some gateways refuse one text with a 403 or a 5xx.
func TestEpisodeThatLooksLikeAnOutageDoesNotBlockTheOthers(t *testing.T) {
	llm := newFlakyLLM(t)
	s, db, _ := newRetryService(t, llm, 1)
	llm.answer(http.StatusForbidden, "ようこそ")
	s.translateRun(t.Context())
	if rows := storyRows(t, db); rows != "" {
		t.Fatalf("rows after the first run = %s", rows)
	}
	s.translateRun(t.Context())
	if rows := storyRows(t, db); rows != "event_02_02:done:1 sp_05_01:done:1" {
		t.Fatalf("rows after the second run = %s", rows)
	}
	llm.calls.Store(0)
	s.translateRun(t.Context())
	if n := llm.calls.Load(); n != 0 {
		t.Fatalf("the episode was sent again at once (%d requests)", n)
	}

	// After the wait it comes behind the episodes that never ended a run.
	s.heldBack["event_02_01"] = time.Now().Add(-failedRetryAfter)
	db.StoryTranslation.Delete().ExecX(t.Context())
	s.translateRun(t.Context())
	if rows := storyRows(t, db); !strings.Contains(rows, "event_02_02:done:1") {
		t.Fatalf("rows after the wait = %s", rows)
	}
	llm.recover()
	s.heldBack["event_02_01"] = time.Now().Add(-failedRetryAfter)
	s.translateRun(t.Context())
	if rows := storyRows(t, db); rows != allStoriesDone {
		t.Fatalf("rows after the recovery = %s", rows)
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
	if strings.Contains(log.String(), "[ERROR]") || len(s.heldBack) != 0 || storyRows(t, db) != "" {
		t.Fatalf("held back %v, rows %q:\n%s", s.heldBack, storyRows(t, db), log)
	}
}
