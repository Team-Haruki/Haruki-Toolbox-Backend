package bootstrap

import (
	"os"
	"reflect"
	"strings"
	"testing"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"

	"github.com/valyala/fasthttp"
)

// Every body is in memory before a handler or a login check runs. A new route
// gets the small default; one that takes more has to be added here on purpose.
func TestOnlyGameDataRoutesTakeLargeBodies(t *testing.T) {
	golden, err := os.ReadFile("../../api/testdata/routes.golden")
	if err != nil {
		t.Fatal(err)
	}
	uploadLimit := uploadBodyLimit(harukiConfig.Config{})
	if uploadLimit != 64<<20 || fiberConfig(harukiConfig.Config{}).BodyLimit != uploadLimit {
		t.Fatalf("upload body limit = %d", uploadLimit)
	}
	var large []string
	for _, route := range strings.Split(strings.TrimSpace(string(golden)), "\n") {
		method, path, _ := strings.Cut(route, " ")
		var header fasthttp.RequestHeader
		header.SetMethod(method)
		header.SetRequestURI(strings.ReplaceAll(path, ":", "x"))
		switch limit := requestBodyLimit(&header, uploadLimit); {
		case limit == uploadLimit:
			large = append(large, route)
		case limit <= 0 || limit > defaultRequestBodyLimit:
			t.Errorf("%s: body limit %d", route, limit)
		}
	}
	want := []string{
		"POST /api/harukiproxy/:server/:user_id/:data_type/upload",
		"POST /api/harukiproxy/v3/:server/:user_id/:data_type/upload",
		"POST /api/ios/proxy/:server/user/:user_id/mysekai",
		"POST /api/ios/script/:upload_code/upload",
		"POST /api/ios/script/upload",
		"POST /api/manual/:server/:user_id/:data_type/upload",
		"POST /api/oauth2/game-data/:server/:data_type/:user_id",
		"POST /harukiproxy/:server/:user_id/:data_type/upload",
		"POST /harukiproxy/v3/:server/:user_id/:data_type/upload",
		"POST /internal/upload/:server/:user_id/:data_type",
		"POST /ios/proxy/:server/user/:user_id/mysekai",
		"POST /ios/script/:upload_code/upload",
		"POST /ios/script/upload",
		"PUT /api/ios/proxy/:server/user/:user_id/mysekai/birthday-party/:party_id/delivery",
		"PUT /ios/proxy/:server/user/:user_id/mysekai/birthday-party/:party_id/delivery",
	}
	if !reflect.DeepEqual(large, want) {
		t.Fatalf("routes with the upload body limit:\n%s\nwant:\n%s", strings.Join(large, "\n"), strings.Join(want, "\n"))
	}
}
