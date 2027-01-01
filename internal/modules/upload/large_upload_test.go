package upload

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	platform "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"

	"github.com/gofiber/fiber/v3"
)

// More large uploads than there are places wait for room. An ordinary upload
// must get past them, and none of them may wait forever.
func TestWaitingLargeUploadsDoNotBlockOrdinaryOnes(t *testing.T) {
	env := newInternalUploadTestEnv(t, false)
	deps := env.deps
	deps.DocumentBudget = platform.NewDocumentBudget(1) // one large document at a time

	const maps = 900_000 // about 70 MiB decoded
	doc := append([]byte{0x81, 0xa4}, "rows"...)
	doc = binary.BigEndian.AppendUint32(append(doc, 0xdd), maps)
	large, err := deps.ServerCryptor.Pack(append(doc, bytes.Repeat([]byte{0x80}, maps)...), "jp")
	if err != nil {
		t.Fatal(err)
	}
	game := int64(123)
	upload := func(ctx context.Context, caller string, deps Dependencies, payload []byte) (*platform.Attempt, error) {
		attempt := newAttempt(utils.UploadMethodInternal, len(payload))
		attempt.ActorUserID = caller
		_, err := HandleUpload(ctx, payload, "jp", "suite", &game, nil, env.helper, deps, utils.UploadMethodInternal, attempt)
		return attempt, err
	}

	_, release, _, err := newUploadDataHandler(env.helper, deps).DecodeUploadData(t.Context(), "first", large, "jp", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	type outcome struct {
		attempt *platform.Attempt
		err     error
	}
	var started atomic.Int32
	waiting := deps
	waiting.ValidateUploadIdentity = func(context.Context) error { started.Add(1); return nil }
	impatient, giveUp := context.WithCancel(t.Context())
	defer giveUp()
	gaveUp, patient := make(chan outcome, maxRunningUploads), make(chan outcome, 1)
	go func() {
		attempt, err := upload(t.Context(), "patient", waiting, large)
		patient <- outcome{attempt, err}
	}()
	for i := range cap(gaveUp) {
		go func() {
			attempt, err := upload(impatient, strconv.Itoa(i), waiting, large)
			gaveUp <- outcome{attempt, err}
		}()
	}
	waitFor(t, func() bool { return started.Load() >= maxRunningUploads })

	ordinary, err := deps.ServerCryptor.Pack(map[string]any{"userProfile": map[string]any{"userId": game}}, "jp")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// Without a game store an upload that got through ends at the write.
	if attempt, err := upload(ctx, "ordinary", deps, ordinary); err == nil || attempt.FailureStage != uploadStagePersist {
		t.Fatalf("the ordinary upload ended at %s: %v", attempt.FailureStage, err)
	}

	giveUp()
	for range cap(gaveUp) {
		got := <-gaveUp
		if got.err == nil || got.attempt.HTTPStatus != http.StatusServiceUnavailable || got.attempt.ErrorCode != "temporarily_unavailable" || !got.attempt.Retryable {
			t.Fatalf("an upload that found no room: %+v, %v", got.attempt, got.err)
		}
	}
	release()
	if got := <-patient; got.err == nil || got.attempt.FailureStage == uploadStageDecodePayload {
		t.Fatalf("the upload that kept waiting did not go on: %+v, %v", got.attempt, got.err)
	}
	if held := uploadPlaces.Running(); held != 0 {
		t.Fatalf("%d places are still held", held)
	}
}

func TestBusyUploadTellsWhenToRetry(t *testing.T) {
	mapped := mapUploadProcessingError(errors.Join(errors.New("unpack"), platform.ErrLargeDocumentsBusy))
	if mapped == nil {
		t.Fatal("a busy server answers like a broken upload")
	}
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error { return uploadProcessingErrorResponse(c, mapped) })
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/", nil))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("status %d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
}
