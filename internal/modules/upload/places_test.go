package upload

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	api "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
)

func TestPlacesCountsRunningAndWaitingUploads(t *testing.T) {
	previous := uploadSemaphore
	t.Cleanup(func() { uploadSemaphore = previous })
	synctest.Test(t, func(t *testing.T) {
		uploadSemaphore = make(chan struct{}, 2)
		uploadSemaphore <- struct{}{}
		if got, want := Places(), (PlaceStats{Running: 1, Max: 2}); got != want {
			t.Errorf("places %+v, want %+v", got, want)
		}
		uploadSemaphore <- struct{}{}
		ctx, cancel := context.WithCancel(t.Context())
		userID, done := int64(1), make(chan struct{})
		helper := &api.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{}}
		go func() {
			defer close(done)
			_, _ = HandleUpload(ctx, []byte("x"), "jp", "suite", &userID, nil, helper, Dependencies{BackgroundTasks: background.InlineRunner{}}, "internal")
		}()
		time.Sleep(time.Second)
		if got, want := Places(), (PlaceStats{Running: 2, Max: 2, Waiting: 1}); got != want {
			t.Errorf("places %+v, want %+v", got, want)
		}
		cancel()
		<-done
		if got, want := Places(), (PlaceStats{Running: 2, Max: 2}); got != want {
			t.Errorf("places %+v, want %+v", got, want)
		}
	})
}
