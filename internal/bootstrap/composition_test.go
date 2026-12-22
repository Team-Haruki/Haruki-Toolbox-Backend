package bootstrap

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/ent/toolbox/schema"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiHandler "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

// The queues that the upload routes get are the ones the shutdown gives up.
func TestShutdownClosesTheUploadQueues(t *testing.T) {
	application, listening := newShutdownTestApplication(nil)
	application.shutdownTimeout = time.Minute
	fanout := application.newUploadFanout()
	ctx, cancel := context.WithCancel(t.Context())
	go func() { <-listening; cancel() }()
	if err := application.Serve(ctx); err != nil {
		t.Fatal(err)
	}
	handler := &harukiHandler.DataHandler{
		Fanout:   fanout,
		Logger:   harukiLogger.NewLogger("upload", "ERROR", nil),
		DataSync: harukiHandler.NewDataSyncConfig(harukiConfig.ThirdPartyDataProviderConfig{EndpointSakura: "http://provider.example.test"}),
	}
	account := int64(1)
	handler.RunUploadFanout([]byte("x"), nil, utils.SupportedDataUploadServerJP, utils.UploadDataTypeSuite, &account,
		harukiAPIHelper.HarukiToolboxGameAccountPrivacySettings{Suite: &schema.SuiteDataPrivacySettings{AllowSakura: true}}, false, func() {})
	if st := fanout.Stats().DataSync; st.Dropped != 1 || st.Active != 0 || st.Completed != 0 {
		t.Errorf("a push after the shutdown was taken: %+v", st)
	}
}

// Operators see the warnings about their configuration in the log of the start,
// also when a dependency then fails.
func TestStartLogsConfigurationWarnings(t *testing.T) {
	refused, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(refused.Addr().String())
	_ = refused.Close()
	t.Cleanup(func() { harukiLogger.SetGlobalFileWriter(nil) })

	var cfg harukiConfig.Config
	cfg.Backend.LogLevel = "INFO"
	cfg.Backend.MainLogFile = filepath.Join(t.TempDir(), "main.log")
	cfg.Redis.Host = "127.0.0.1"
	cfg.Redis.Port, _ = strconv.Atoi(port)
	application := &Application{}
	if _, err := acquireApplicationResources(cfg, application); err == nil || !strings.Contains(err.Error(), "init Redis") {
		t.Fatalf("err = %v, want the start to stop at Redis", err)
	}
	if err := application.closeResources(); err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(cfg.Backend.MainLogFile)
	if err != nil {
		t.Fatal(err)
	}
	warnings := configurationWarnings(cfg)
	if len(warnings) == 0 {
		t.Fatal("the configuration of this test gives no warnings")
	}
	for _, warning := range warnings {
		if !strings.Contains(string(log), warning) {
			t.Errorf("the log lacks %q:\n%s", warning, log)
		}
	}
}
