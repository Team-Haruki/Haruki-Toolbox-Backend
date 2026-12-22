package data

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v3"
)

type publishedEnv struct {
	app    *fiber.App
	cache  *miniredis.Miniredis
	load   func(c fiber.Ctx) (string, error)
	reader func(c fiber.Ctx) PublishedReader
}

// newPublishedEnv serves /:surface/:client/:caller?doc= from the cache entry
// doc or from load. The client "-" is none.
func newPublishedEnv(t *testing.T) *publishedEnv {
	t.Helper()
	cache := miniredis.RunT(t)
	port, _ := strconv.Atoi(cache.Port())
	redis := harukiRedis.NewRedisClient(harukiConfig.RedisConfig{Host: cache.Host(), Port: port}, "test-sign-token")
	t.Cleanup(func() { _ = redis.Close() })
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{Redis: redis}}
	env := &publishedEnv{app: fiber.New(), cache: cache}
	env.app.Get("/:surface/:client/:caller", func(c fiber.Ctx) error {
		reader := PublishedReader{Surface: c.Params("surface"), Caller: c.Params("caller")}
		if client := c.Params("client"); client != "-" {
			reader.ClientID = client
		}
		err := ServePublishedGameData(c.Context(), c, helper, reader, c.Query("doc"), func() (string, error) { return env.load(c) })
		if errors.Is(err, ErrPublishedReadsBusy) {
			return RespondPublishedReadsBusy(c)
		}
		return err
	})
	return env
}

func (e *publishedEnv) get(t *testing.T, target string, header ...string) (*http.Response, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := e.app.Test(req, fiber.TestConfig{Timeout: time.Minute})
	if err != nil {
		t.Error(err)
		return &http.Response{Header: http.Header{}}, ""
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(body)
}

// One caller, one OAuth2 client and one surface each leave places to the
// others, and the total stays at four.
func TestPublishedReadsAreShared(t *testing.T) {
	for _, tc := range []struct {
		name            string
		busy            []string // targets that ask again and again
		others          []string
		renders, atMost int32
	}{
		{"public address", []string{"/public/-/a", "/public/-/a", "/public/-/a", "/public/-/a", "/public/-/a"}, []string{"/public/-/b", "/oauth2/x/u"}, 2, 2},
		{"public surface", []string{"/public/-/a", "/public/-/b", "/public/-/c", "/public/-/d", "/public/-/e"}, []string{"/oauth2/x/u"}, 3, 3},
		{"OAuth2 user", []string{"/oauth2/x/u", "/oauth2/x/u", "/oauth2/x/u"}, []string{"/oauth2/x/v", "/oauth2/y/u2"}, 1, 1},
		{"OAuth2 client", []string{"/oauth2/x/u", "/oauth2/x/v", "/oauth2/x/w"}, []string{"/oauth2/y/z", "/public/-/a"}, 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newPublishedEnv(t)
			held, release := make(chan struct{}, 10), make(chan struct{})
			var running, peak atomic.Int32
			env.load = func(c fiber.Ctx) (string, error) {
				if c.Query("hold") == "" {
					return "{}", nil
				}
				now := running.Add(1)
				defer running.Add(-1)
				for old := peak.Load(); now > old && !peak.CompareAndSwap(old, now); old = peak.Load() {
				}
				held <- struct{}{}
				<-release
				return "{}", nil
			}
			var wg sync.WaitGroup
			for _, target := range tc.busy {
				wg.Go(func() { env.get(t, target+"?hold=1") })
			}
			for range tc.renders {
				<-held
			}
			for _, target := range tc.others {
				if resp, _ := env.get(t, target); resp.StatusCode != http.StatusOK {
					t.Errorf("%s: %d although a place is kept for it", target, resp.StatusCode)
				}
			}
			close(release)
			wg.Wait()
			if peak.Load() > tc.atMost {
				t.Errorf("%d reads ran at a time, want at most %d", peak.Load(), tc.atMost)
			}
			if publishedRenders.Running() != 0 || publishedCacheHits.Running() != 0 {
				t.Error("places are still held")
			}
		})
	}
}

func TestPublishedCacheHitsNeedNoRenderPlaceUnlessDecodingIsLarge(t *testing.T) {
	patience := publishedReadPatience
	publishedReadPatience = 0
	defer func() { publishedReadPatience = patience }()
	env := newPublishedEnv(t)
	env.load = func(fiber.Ctx) (string, error) { return "", errors.New("the entry was not used") }
	small := `{"a":"` + strings.Repeat("x", 1000) + `"}`
	large := `{"a":"` + strings.Repeat("x", maxDecodedCacheHit) + `"}`
	for key, body := range map[string]string{"small": small, "large": large} {
		stored, err := CompressGameDataBody([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		_ = env.cache.Set(key, stored)
	}
	_ = env.cache.Set("plain", small)
	check := func(doc, accept string, status int, want string) {
		t.Helper()
		resp, body := env.get(t, "/public/-/a?doc="+doc, "Accept-Encoding", accept)
		if resp.StatusCode != status || status == http.StatusOK && accept == "identity" && body != want {
			t.Errorf("%s for %s: %d, %d bytes", doc, accept, resp.StatusCode, len(body))
		}
		if status == http.StatusServiceUnavailable && (resp.Header.Get("Retry-After") != "1" || !strings.Contains(body, "game data reads are busy")) {
			t.Errorf("refusal = %v %s", resp.Header, body)
		}
	}
	func() {
		for _, surface := range []string{"a", "b", "c", "d"} {
			release, _, ok := publishedRenders.Acquire(t.Context(), 0, PublishedReader{Surface: surface}.renderShares()...)
			if !ok {
				t.Fatal("a render place was not free")
			}
			defer release()
		}
		check("small", "gzip", http.StatusOK, small)
		check("large", "gzip", http.StatusOK, large)
		check("small", "identity", http.StatusOK, small)
		check("plain", "identity", http.StatusOK, small)
		check("large", "identity", http.StatusServiceUnavailable, "")
		check("missing", "gzip", http.StatusServiceUnavailable, "")
	}()
	check("large", "identity", http.StatusOK, large)
}

// Subscribers of one webhook ask for the same document at the same moment. Those
// that had to wait find what the first one stored.
func TestPublishedReadsThatWaitedLookAtTheCacheAgain(t *testing.T) {
	env := newPublishedEnv(t)
	entered, release := make(chan struct{}, 10), make(chan struct{})
	var loads atomic.Int32
	env.load = func(fiber.Ctx) (string, error) {
		loads.Add(1)
		entered <- struct{}{}
		<-release
		_ = env.cache.Set("doc", `{"fresh":true}`)
		return `{"fresh":true}`, nil
	}
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			if resp, body := env.get(t, "/public/-/a?doc=doc"); resp.StatusCode != http.StatusOK || body != `{"fresh":true}` {
				t.Errorf("%d %s", resp.StatusCode, body)
			}
		})
	}
	<-entered
	<-entered
	for publishedRenders.Waiting() < 4 {
		time.Sleep(time.Millisecond)
	}
	close(release)
	wg.Wait()
	if loads.Load() != 2 {
		t.Errorf("%d reads rendered the document, want the two that ran at first", loads.Load())
	}
}
