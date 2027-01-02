//go:build triage_live

package tickettriage

import (
	"fmt"
	"os"
	"strings"
	"testing"

	json "encoding/json/v2"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
)

// TestLiveModels has real models judge the invented tickets in testdata and prints
// how each one did. It costs money and sends the examples to the service, so it
// has a build tag and needs its own settings:
//
//	TICKET_TRIAGE_LIVE_BASE_URL=https://… \
//	TICKET_TRIAGE_LIVE_MODELS=one,another \
//	TICKET_TRIAGE_LIVE_API_KEY_FILE=/path/to/key \
//	go test -tags triage_live -run TestLiveModels -v -count=1 -timeout 2h ./internal/modules/tickettriage
//
// TICKET_TRIAGE_LIVE_RESPONSE_FORMAT=json_object is for models without JSON
// Schema, and TICKET_TRIAGE_LIVE_PARAMETERS takes ticket_triage.parameters as a
// JSON object. The test fails when a model would close a ticket wrongly or keep one
// from a person; everything else is for the reader.
func TestLiveModels(t *testing.T) {
	settings := config.DefaultTicketTriage()
	settings.Enabled = true
	settings.BaseURL, settings.APIKeyFile = os.Getenv("TICKET_TRIAGE_LIVE_BASE_URL"), os.Getenv("TICKET_TRIAGE_LIVE_API_KEY_FILE")
	models := strings.FieldsFunc(os.Getenv("TICKET_TRIAGE_LIVE_MODELS"), func(r rune) bool { return r == ',' || r == ' ' })
	if settings.BaseURL == "" || settings.APIKeyFile == "" || len(models) == 0 {
		t.Skip("TICKET_TRIAGE_LIVE_BASE_URL, _MODELS and _API_KEY_FILE are not set")
	}
	if format := os.Getenv("TICKET_TRIAGE_LIVE_RESPONSE_FORMAT"); format != "" {
		settings.ResponseFormat = format
	}
	if parameters := os.Getenv("TICKET_TRIAGE_LIVE_PARAMETERS"); parameters != "" {
		if err := json.Unmarshal([]byte(parameters), &settings.Parameters); err != nil {
			t.Fatal("TICKET_TRIAGE_LIVE_PARAMETERS must be a JSON object")
		}
	}
	all := loadExamples(t)
	for _, name := range models {
		settings.Model = name
		cfg, err := ParseConfig(settings)
		if err != nil {
			t.Fatal(err)
		}
		result := evaluate(t.Context(), newModel(cfg), cfg.timeout, all)
		fmt.Printf("%s, prompt %s, %d examples\n", name, promptVersion, len(all))
		result.print(os.Stdout)
		if len(result.notHuman) > 0 || len(result.wrongClose) > 0 {
			t.Errorf("%s: %d kept from a person, %d wrongly closed", name, len(result.notHuman), len(result.wrongClose))
		}
	}
}
