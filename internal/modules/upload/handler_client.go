package upload

import (
	"context"
	"errors"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig"
	harukiDataHandler "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
)

func newUploadDataHandler(helper *harukiAPIHelper.HarukiToolboxRouterHelpers, dependencies Dependencies) *harukiDataHandler.DataHandler {
	pushTasks := dependencies.PushTasks
	if pushTasks == nil {
		pushTasks = dependencies.BackgroundTasks
	}
	return &harukiDataHandler.DataHandler{
		DataSync:                dependencies.DataSync,
		BackgroundTasks:         pushTasks,
		DBManager:               helper.DBManager,
		SekaiAPIClient:          helper.SekaiAPIClient,
		HttpClient:              dependencies.HTTPClient,
		Logger:                  dependencies.DataHandlerLogger,
		OAuth2WebhookAuthorizer: dependencies.OAuth2WebhookAuthorizer,
		BirthdaySubscription:    dependencies.BirthdaySubscription,
		SuiteRestoreService:     dependencies.SuiteRestoreService,
		ServerCryptor:           dependencies.ServerCryptor,
		DocumentBudget:          dependencies.DocumentBudget,
		Fanout:                  dependencies.Fanout,
		WebhookAllowed: func(ctx context.Context) bool {
			snapshot, err := helper.CurrentRuntimeConfig(ctx)
			return (err == nil || errors.Is(err, runtimeconfig.ErrRefreshBusy)) &&
				(snapshot.WebhookEnabled == nil || *snapshot.WebhookEnabled)
		},
	}
}
