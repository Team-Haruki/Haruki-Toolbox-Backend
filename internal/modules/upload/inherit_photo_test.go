package upload

import (
	"errors"
	"strings"
	"testing"

	platform "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
)

// What the job runner tells apart is the error of the real pipeline, however it
// is wrapped on the way.
func TestTransferUploadWithoutAMysekaiPhotoNamesIt(t *testing.T) {
	photo := map[string]any{"imagePath": strings.Repeat("0", 64) + "/" + strings.Repeat("0", 64)}
	cases := []struct {
		name    string
		mysekai map[string]any
		missing bool
	}{
		{name: "no photo list", mysekai: map[string]any{}, missing: true},
		{name: "empty photo list", mysekai: map[string]any{"userMysekaiPhotos": []any{}}, missing: true},
		{name: "photo of another server", mysekai: map[string]any{"userMysekaiPhotos": []any{map[string]any{"imagePath": "x"}}}},
		{name: "photo", mysekai: map[string]any{"userMysekaiPhotos": []any{photo}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newBirthdayPartyPipeline(t, nil)
			stubPersist(t, func(int64) {})
			svc := &inheritService{api: p.helper, deps: p.deps}
			job := &inheritJob{Server: "jp", UploadType: "mysekai", OwnerUserID: "owner"}
			err := svc.uploadData(t.Context(), job, birthdayPartyTestGameUserID, []byte("not a suite"), p.pack(t, map[string]any{"updatedResources": tc.mysekai}))
			if got := errors.Is(err, platform.ErrMysekaiPhotoMissing); got != tc.missing {
				t.Fatalf("err = %v, photo missing = %t, want %t", err, got, tc.missing)
			}
		})
	}
}

func TestMissingPhotoMessageSaysWhatToDo(t *testing.T) {
	if got := jobMessages[codeMysekaiPhotoMissing]; got != "你的烤森新手任务中没有完成拍照任务，请先继续完成烤森新手任务" {
		t.Fatalf("message = %q", got)
	}
	if unusedCodeClaims[codeMysekaiPhotoMissing] {
		t.Fatal("the code was used by then")
	}
}
