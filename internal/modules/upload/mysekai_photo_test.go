package upload

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	config "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	api "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	platform "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

func mysekaiDocument(photos ...any) map[string]any {
	return map[string]any{"updatedResources": map[string]any{"userMysekaiPhotos": photos}}
}

// ★ The game asks for this document when the player enters MySekai, and only
// there can they take the photo that the upload lacks. So they get in.
func TestProxyPassesTheAnswerOnWithoutAMysekaiPhoto(t *testing.T) {
	previousCall := proxyCallAPI
	t.Cleanup(func() { proxyCallAPI = previousCall })
	var gameBody []byte
	proxyCallAPI = func(context.Context, map[string]string, string, harukiUtils.SupportedDataUploadServer, harukiUtils.UploadDataType, []byte, map[string]string, string, int64, *int64, int) (*harukiUtils.SekaiDataRetrieverResponse, error) {
		// The status is not the 200 of the game, to tell it from one of ours.
		return &harukiUtils.SekaiDataRetrieverResponse{RawBody: gameBody, StatusCode: http.StatusAccepted, NewHeaders: map[string][]string{"X-Session-Token": {"next-token"}}}, nil
	}
	p := newBirthdayPartyPipeline(t, nil)
	stubPersist(t, func(int64) { t.Error("the document was stored") })
	var log bytes.Buffer
	previousLogger := harukiLogger.DefaultLogger
	t.Cleanup(func() { harukiLogger.SetDefaultLogger(previousLogger) })
	harukiLogger.SetDefaultLogger(harukiLogger.NewLogger("PhotoTest", "INFO", &log))
	app := fiber.New()
	app.Use(api.LogInternalErrors)
	app.Post("/ios/proxy/:server/user/:user_id/mysekai", handleIOSProxyMysekai(p.helper, p.deps, p.deps.DataHandlerLogger))

	for _, tc := range []struct {
		name     string
		document map[string]any
		passedOn bool
	}{
		{"no photo list", map[string]any{"updatedResources": map[string]any{}}, true},
		{"empty photo list", mysekaiDocument(), true},
		// What is wrong with any other document still costs the game its answer.
		{"photo of another server", mysekaiDocument(map[string]any{"imagePath": "x"}), false},
		{"no resources", map[string]any{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log.Reset()
			gameBody = p.pack(t, tc.document)
			resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/ios/proxy/jp/user/"+strconv.FormatInt(birthdayPartyTestGameUserID, 10)+"/mysekai?isForceAllReloadOnlyMysekai=True", nil))
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			wantStatus, wantReason, wantToken, wantErrors := http.StatusInternalServerError, "", "", 1
			if tc.passedOn {
				wantStatus, wantReason, wantToken, wantErrors = http.StatusAccepted, "mysekai_photo_missing", "next-token", 0
			}
			if resp.StatusCode != wantStatus || bytes.Equal(raw, gameBody) != tc.passedOn || resp.Header.Get("X-Session-Token") != wantToken {
				t.Errorf("status %d, want %d, headers %v, body %q", resp.StatusCode, wantStatus, resp.Header, raw)
			}
			for name, want := range map[string]string{"X-Haruki-Upload-Result": "failed", "X-Haruki-Upload-Error": "invalid_upload_payload", "X-Haruki-Upload-Reason": wantReason} {
				if got := resp.Header.Get(name); got != want {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
			}
			if got := strings.Count(log.String(), "500 POST"); got != wantErrors {
				t.Errorf("%d error lines, want %d: %s", got, wantErrors, log.String())
			}
		})
	}
}

// ★ Everybody else keeps the 400 and is told what is missing: programs by the
// reason where the answer carries one, people by the message.
func TestUploadsWithoutAMysekaiPhotoSaySo(t *testing.T) {
	previous := config.Cfg.SekaiClient
	t.Cleanup(func() { config.Cfg.SekaiClient = previous })
	config.Cfg.SekaiClient = config.SekaiClientConfig{JPServerAPIHost: "jp.example.test"}
	p := newBirthdayPartyPipeline(t, nil)
	p.db.IOSScriptCode.Create().SetUserID("owner").SetUploadCode("owner-code").ExecX(t.Context())
	stubPersist(t, func(int64) { t.Error("the document was stored") })
	// The real pipeline without the second look at the token, which needs Hydra.
	stubRunUpload(t, func(ctx context.Context, data []byte, server harukiUtils.SupportedDataUploadServer, dataType harukiUtils.UploadDataType, gameUserID *int64, userID *string, h *api.HarukiToolboxRouterHelpers, d Dependencies, m harukiUtils.UploadMethod, a ...*platform.Attempt) (*harukiUtils.HandleDataResult, error) {
		d.ValidateUploadIdentity = nil
		return HandleUpload(ctx, data, server, dataType, gameUserID, userID, h, d, m, a...)
	})
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { c.Locals("userID", "owner"); return c.Next() })
	app.Post("/manual/:server/:user_id/:data_type/upload", handleManualUpload(p.helper, p.deps))
	app.Post("/oauth2/:server/:data_type/:user_id", handleOAuth2Upload(p.helper, p.deps))
	app.Post("/harukiproxy/:server/:user_id/:data_type/upload", handleHarukiProxyUpload(p.helper, p.deps))
	app.Post("/script/:upload_code", handleIOSScriptUploadWithValidation(p.helper, p.deps, p.deps.DataHandlerLogger))

	gameUserID := strconv.FormatInt(birthdayPartyTestGameUserID, 10)
	const message = "the MySekai data has no photo yet: finish the photo mission of the MySekai tutorial first"
	for _, tc := range []struct {
		name, path                                     string
		messageWithout, messageOther, code, wantReason string
	}{
		{"manual", "/manual/jp/" + gameUserID + "/mysekai/upload", message, "failed to process upload", "", ""},
		{"OAuth2", "/oauth2/jp/mysekai/" + gameUserID, message, "failed to process upload", "", ""},
		{"HarukiProxy", "/harukiproxy/jp/" + gameUserID + "/mysekai/upload", "failed to process upload", "failed to process upload", "invalid_upload_payload", "mysekai_photo_missing"},
		{"iOS script", "/script/owner-code", "invalid_upload_payload", "invalid_upload_payload", "", "mysekai_photo_missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, document := range []struct {
				id              string
				content         map[string]any
				message, reason string
			}{
				{"without", mysekaiDocument(), tc.messageWithout, tc.wantReason},
				{"other", mysekaiDocument(map[string]any{"imagePath": "x"}), tc.messageOther, ""},
			} {
				req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(p.pack(t, document.content)))
				req.Header.Set("X-Chunk-Index", "0")
				req.Header.Set("X-Total-Chunks", "1")
				req.Header.Set("X-Upload-Id", document.id)
				req.Header.Set("X-Original-Url", "https://jp.example.test/api/user/"+gameUserID+"/mysekai?isForceAllReloadOnlyMysekai=True")
				resp, body := doSkipRequest(t, app, req)
				if resp.StatusCode != http.StatusBadRequest || body.Status != http.StatusBadRequest || body.Message != document.message || body.Data.ErrorCode != tc.code || body.Data.Reason != document.reason {
					t.Errorf("%s: %d %+v, want 400 %q with code %q and reason %q", document.id, resp.StatusCode, body, document.message, tc.code, document.reason)
				}
			}
		})
	}
	rows := p.db.UploadLog.Query().AllX(t.Context())
	if len(rows) != 8 {
		t.Errorf("%d upload logs, want one for each of the 8 uploads", len(rows))
	}
	for _, row := range rows {
		if row.ErrorCode == nil || *row.ErrorCode != "invalid_upload_payload" || row.FailureStage == nil || *row.FailureStage != uploadStagePreprocess {
			t.Errorf("upload log: code %v, stage %v", row.ErrorCode, row.FailureStage)
		}
	}
}

// Only the same document would be refused again: the next one may have a photo,
// so these are recorded like every other failure.
func TestAMissingMysekaiPhotoIsNotARefusal(t *testing.T) {
	p := newBirthdayPartyPipeline(t, nil)
	game, owner, document := birthdayPartyTestGameUserID, "owner", p.pack(t, mysekaiDocument())
	for range refusalLogLimit + 2 {
		attempt := newAttempt(harukiUtils.UploadMethodManual, len(document))
		_, err := HandleUpload(t.Context(), document, "jp", harukiUtils.UploadDataTypeMysekai, &game, &owner, p.helper, p.deps, harukiUtils.UploadMethodManual, attempt)
		if kind := uploadRefusalKind(err); err == nil || kind != "" || attempt.Unrecorded {
			t.Fatalf("%v counts as %q, unrecorded %t", err, kind, attempt.Unrecorded)
		}
	}
	if rows := p.uploadLogs(t); rows != refusalLogLimit+2 {
		t.Fatalf("%d rows, want %d", rows, refusalLogLimit+2)
	}
}
