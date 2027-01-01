package upload

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	api "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	platform "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	database "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	redisManager "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v3"
	goredis "github.com/redis/go-redis/v9"
)

// refusalPipeline is the real upload pipeline for "owner" and their verified CN
// account 777, for whom CN MySekai is not open.
type refusalPipeline struct {
	db     *postgresql.Client
	redis  *miniredis.Miniredis
	helper *api.HarukiToolboxRouterHelpers
	deps   Dependencies
	log    bytes.Buffer
}

func newRefusalPipeline(t *testing.T) *refusalPipeline {
	t.Helper()
	p := &refusalPipeline{db: enttest.Open(t, "sqlite3", uniqueUploadAuditSQLiteDSN(t, "refusal")), redis: miniredis.RunT(t)}
	t.Cleanup(func() { _ = p.db.Close() })
	client := goredis.NewClient(&goredis.Options{Addr: p.redis.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	for _, id := range []string{"owner", "stranger"} {
		p.db.User.Create().SetID(id).SetName(id).SetEmail(id + "@example.com").SetAllowCnMysekai(false).ExecX(t.Context())
	}
	p.db.GameAccountBinding.Create().SetServer("cn").SetGameUserID("777").SetVerified(true).SetUserID("owner").ExecX(t.Context())
	p.helper = &api.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{DB: p.db, Redis: &redisManager.HarukiRedisManager{Redis: client}}}
	p.deps = testUploadDependencies()
	p.deps.BackgroundTasks = background.InlineRunner{}
	p.deps.DataHandlerLogger = harukiLogger.NewLogger("RefusalTest", "INFO", &p.log)
	return p
}

// upload sends one document n times and returns how many upload logs that wrote.
func (p *refusalPipeline) upload(t *testing.T, n int, actor string, method harukiUtils.UploadMethod, dataType harukiUtils.UploadDataType, want error) int {
	t.Helper()
	before := p.db.UploadLog.Query().CountX(t.Context())
	game := int64(777)
	var user *string
	if actor != "" {
		user = &actor
	}
	for i := range n {
		attempt := newAttempt(method, 1)
		_, err := HandleUpload(t.Context(), []byte("x"), harukiUtils.SupportedDataUploadServerCN, dataType, &game, user, p.helper, p.deps, method, attempt)
		if !errors.Is(err, want) {
			t.Fatalf("upload %d: %v, want %v", i+1, err, want)
		}
		// A refusal that is not recorded is answered like the others.
		if status, code := uploadFailure(attempt); status != 403 || code != "upload_not_allowed" || attempt.Retryable {
			t.Fatalf("upload %d is answered %d %s, retryable %t", i+1, status, code, attempt.Retryable)
		}
	}
	return p.db.UploadLog.Query().CountX(t.Context()) - before
}

// ★ A program that repeats a refused upload does not fill the upload log.
func TestARepeatedRefusalIsRecordedOnlyAFewTimes(t *testing.T) {
	p := newRefusalPipeline(t)
	mysekai, manual := harukiUtils.UploadDataTypeMysekai, harukiUtils.UploadMethodManual
	if rows := p.upload(t, refusalLogLimit+5, "owner", manual, mysekai, errUploadCNMysekaiDenied); rows != refusalLogLimit {
		t.Fatalf("%d refusals of one kind wrote %d rows, want %d", refusalLogLimit+5, rows, refusalLogLimit)
	}
	if lines, notes := strings.Count(p.log.String(), "Upload failed"), strings.Count(p.log.String(), "not recorded for up to 24h"); lines != refusalLogLimit || notes != 1 {
		t.Fatalf("%d log lines, %d of them say that it was the last, want %d and 1:\n%s", lines, notes, refusalLogLimit, p.log.String())
	}

	// Everything that is not the same kind has its own count: nobody can hide
	// what others do, and another problem of the same user stays visible.
	for name, rows := range map[string]int{
		"another data type": p.upload(t, 1, "owner", manual, harukiUtils.UploadDataTypeMysekaiBirthdayParty, errUploadCNMysekaiDenied),
		"another method":    p.upload(t, 1, "owner", harukiUtils.UploadMethodHarukiProxy, mysekai, errUploadCNMysekaiDenied),
		"no known caller":   p.upload(t, 1, "", harukiUtils.UploadMethodIOSProxy, mysekai, errUploadCNMysekaiDenied),
		"another caller":    p.upload(t, 1, "stranger", manual, mysekai, errUploadOwnershipMismatch),
	} {
		if rows != 1 {
			t.Errorf("%s: %d rows, want 1", name, rows)
		}
	}
	p.db.User.UpdateOneID("owner").SetBanned(true).ExecX(t.Context())
	if rows := p.upload(t, 1, "", harukiUtils.UploadMethodIOSProxy, mysekai, errUploadOwnerBanned); rows != 1 {
		t.Errorf("another cause: %d rows, want 1", rows)
	}
	p.db.User.UpdateOneID("owner").SetBanned(false).ExecX(t.Context())

	// The next day it is recorded again.
	p.redis.FastForward(refusalLogWindow)
	if rows := p.upload(t, refusalLogLimit+1, "owner", manual, mysekai, errUploadCNMysekaiDenied); rows != refusalLogLimit {
		t.Fatalf("after the window: %d rows, want %d", rows, refusalLogLimit)
	}
}

// Without Redis nobody counts, so nothing is left out.
func TestRefusalsAreRecordedWithoutRedis(t *testing.T) {
	p := newRefusalPipeline(t)
	_ = p.helper.DBManager.Redis.Redis.Close()
	n := refusalLogLimit + 2
	if rows := p.upload(t, n, "owner", harukiUtils.UploadMethodManual, harukiUtils.UploadDataTypeMysekai, errUploadCNMysekaiDenied); rows != n {
		t.Fatalf("%d rows, want %d", rows, n)
	}
}

// The sender may close the connection; its refusals count all the same.
func TestARefusalCountsWhenTheSenderIsGone(t *testing.T) {
	p := newRefusalPipeline(t)
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	uc := &uploadContext{Server: "cn", DataType: "mysekai", ExpectedGameUserID: 777, UploadMethod: harukiUtils.UploadMethodManual, Attempt: &platform.Attempt{ActorUserID: "owner"}}
	for i := 1; i <= refusalLogLimit+1; i++ {
		if record, last := countRefusal(gone, p.helper, uc, "cn_mysekai"); record != (i <= refusalLogLimit) || last != (i == refusalLogLimit) {
			t.Fatalf("refusal %d: record %t, last %t", i, record, last)
		}
	}
	uc.Attempt.ActorUserID = "delegate"
	if record, _ := countRefusal(gone, p.helper, uc, "cn_mysekai"); !record {
		t.Fatal("the refusals of one caller hide those of another")
	}
}

// Other failures are not refusals: every one of them is recorded.
func TestOnlyRefusalsAreCounted(t *testing.T) {
	kinds := map[string]error{}
	for _, err := range []error{errUploadOwnershipMismatch, errUploadDataDeleted, errUploadOwnerBanned, errUploadCNMysekaiDenied} {
		kind := uploadRefusalKind(err)
		if other, taken := kinds[kind]; kind == "" || taken {
			t.Errorf("%v counts as %q, as does %v", err, kind, other)
		}
		kinds[kind] = err
	}
	for _, err := range []error{nil, errors.New("decode"), platform.ErrMysekaiPhotoMissing, context.DeadlineExceeded, errUploadsBusy} {
		if kind := uploadRefusalKind(err); kind != "" {
			t.Errorf("%v counts as %s", err, kind)
		}
	}
	p := newRefusalPipeline(t)
	game, owner := int64(777), "owner"
	for range refusalLogLimit + 2 {
		if _, err := HandleUpload(t.Context(), []byte("x"), "cn", harukiUtils.UploadDataTypeSuite, &game, &owner, p.helper, p.deps, harukiUtils.UploadMethodManual); err == nil {
			t.Fatal("an unreadable document was accepted")
		}
	}
	if rows := p.db.UploadLog.Query().CountX(t.Context()); rows != refusalLogLimit+2 {
		t.Fatalf("%d rows, want %d", rows, refusalLogLimit+2)
	}
}

// The game's request goes through our proxy, so only the headers can tell the
// notification script why the upload was refused.
func TestProxyNamesTheReasonOfARefusal(t *testing.T) {
	previous := proxyCallAPI
	t.Cleanup(func() { proxyCallAPI = previous })
	proxyCallAPI = func(context.Context, map[string]string, string, harukiUtils.SupportedDataUploadServer, harukiUtils.UploadDataType, []byte, map[string]string, string, int64, *int64, int) (*harukiUtils.SekaiDataRetrieverResponse, error) {
		return &harukiUtils.SekaiDataRetrieverResponse{RawBody: []byte("game body"), StatusCode: 200}, nil
	}
	app := fiber.New()
	app.Get("/:server/:user_id", HandleProxyUpload("", harukiUtils.UploadDataTypeMysekai, nil, testUploadDependencies(), nil))
	for err, want := range map[error]string{errUploadCNMysekaiDenied: "cn_mysekai_not_allowed", errUploadOwnerBanned: "", errUploadOwnershipMismatch: ""} {
		stubRunUpload(t, failingUpload(uploadStageAccountPolicy, err))
		resp, testErr := app.Test(httptest.NewRequest("GET", "/cn/777", nil))
		if testErr != nil {
			t.Fatal(testErr)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 403 || resp.Header.Get(proxyUploadErrorHeader) != "upload_not_allowed" || resp.Header.Get(proxyUploadReasonHeader) != want {
			t.Errorf("%v: status %d, headers %v, body %s", err, resp.StatusCode, resp.Header, raw)
		}
	}
}

// The line that the internal entrance writes itself follows the same count.
func TestInternalUploadStopsLoggingARepeatedRefusal(t *testing.T) {
	p := newRefusalPipeline(t)
	p.deps.InternalUpload = testInternalUploadConfig(t)
	var log bytes.Buffer
	app := fiber.New()
	app.Post(InternalUploadPath, handleInternalUpload(p.helper, p.deps, time.Now, harukiLogger.NewLogger("RefusalTest", "INFO", &log)))
	for i := range refusalLogLimit + 3 {
		req := httptest.NewRequest("POST", "/internal/upload/cn/777/mysekai", strings.NewReader("x"))
		req.Header.Set("Authorization", "Bearer "+testInternalUploadToken)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 403 || !strings.Contains(string(raw), `"error_code":"upload_not_allowed"`) || !strings.Contains(string(raw), `"reason":"cn_mysekai_not_allowed"`) {
			t.Fatalf("upload %d: %d %s", i+1, resp.StatusCode, raw)
		}
	}
	if lines, rows := strings.Count(log.String(), "event=rejected"), p.db.UploadLog.Query().CountX(t.Context()); lines != refusalLogLimit || rows != refusalLogLimit {
		t.Fatalf("%d lines and %d rows, want %d of each", lines, rows, refusalLogLimit)
	}
}

// A Redis that takes the command and never answers holds the refused sender for
// refusalCountTimeout only.
func TestARefusalDoesNotWaitForASilentRedis(t *testing.T) {
	p := newRefusalPipeline(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	var silent atomic.Bool
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", p.redis.Addr())
			if err != nil {
				_ = conn.Close()
				return
			}
			go func() { _, _ = io.Copy(server, conn); _ = server.Close() }()
			go func() {
				defer func() { _ = conn.Close() }()
				buf := make([]byte, 4096)
				for {
					n, err := server.Read(buf)
					if err != nil {
						return
					}
					if silent.Load() {
						continue
					}
					if _, err := conn.Write(buf[:n]); err != nil {
						return
					}
				}
			}()
		}
	}()
	client := goredis.NewClient(&goredis.Options{Addr: listener.Addr().String()})
	t.Cleanup(func() { _ = client.Close() })
	p.helper.DBManager.Redis = &redisManager.HarukiRedisManager{Redis: client}
	uc := &uploadContext{Server: "cn", DataType: "mysekai", ExpectedGameUserID: 777, UploadMethod: harukiUtils.UploadMethodManual, Attempt: &platform.Attempt{}}
	countRefusal(t.Context(), p.helper, uc, "cn_mysekai")
	if n := len(p.redis.Keys()); n != 1 {
		t.Fatalf("%d counters behind the relay, want 1", n)
	}
	silent.Store(true)
	started := time.Now()
	if record, _ := countRefusal(t.Context(), p.helper, uc, "cn_mysekai"); !record {
		t.Fatal("a refusal that nobody counted is left out")
	}
	if waited := time.Since(started); waited < refusalCountTimeout/2 || waited > 3*refusalCountTimeout {
		t.Fatalf("waited %s, want about %s", waited, refusalCountTimeout)
	}
}
