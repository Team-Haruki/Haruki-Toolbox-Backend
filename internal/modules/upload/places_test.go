package upload

import (
	"context"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	api "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/fairslots"
)

func TestPlacesCountsRunningAndWaitingUploads(t *testing.T) {
	previous := uploadPlaces
	t.Cleanup(func() { uploadPlaces = previous })
	synctest.Test(t, func(t *testing.T) {
		uploadPlaces = fairslots.New(2, 4)
		for running := range 2 {
			release, _, _ := uploadPlaces.Acquire(t.Context(), 0, fairslots.Share{Name: strconv.Itoa(running), Running: 1})
			defer release()
			if got, want := Places(), (PlaceStats{Running: running + 1, Max: maxRunningUploads}); got != want {
				t.Errorf("places %+v, want %+v", got, want)
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		userID, done := int64(1), make(chan struct{})
		helper := &api.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{}}
		go func() {
			defer close(done)
			_, _ = HandleUpload(ctx, []byte("x"), "jp", "suite", &userID, nil, helper, Dependencies{BackgroundTasks: background.InlineRunner{}}, "internal")
		}()
		time.Sleep(time.Second)
		if got, want := Places(), (PlaceStats{Running: 2, Max: maxRunningUploads, Waiting: 1}); got != want {
			t.Errorf("places %+v, want %+v", got, want)
		}
		cancel()
		<-done
		if got, want := Places(), (PlaceStats{Running: 2, Max: maxRunningUploads}); got != want {
			t.Errorf("places %+v, want %+v", got, want)
		}
	})
}
