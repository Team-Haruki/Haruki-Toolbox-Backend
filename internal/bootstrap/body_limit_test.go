package bootstrap

import (
	"os"
	"reflect"
	"strings"
	"testing"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/userprofile"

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
		case method == "POST" && strings.Contains(path, "/ios/script/"):
			// Scripts send chunks of up to 10 MiB.
			if limit != 12<<20 {
				t.Errorf("%s: body limit %d", route, limit)
			}
		case limit == uploadLimit:
			large = append(large, route)
		case path == "/api/user/:toolbox_user_id/profile":
			if limit != userprofile.ProfileRequestBodyLimit { // an avatar
				t.Errorf("%s: body limit %d", route, limit)
			}
		case limit <= 0 || limit > defaultRequestBodyLimit:
			t.Errorf("%s: body limit %d", route, limit)
		}
	}
	want := []string{
		"POST /api/harukiproxy/:server/:user_id/:data_type/upload",
		"POST /api/harukiproxy/v3/:server/:user_id/:data_type/upload",
		"POST /api/manual/:server/:user_id/:data_type/upload",
		"POST /api/oauth2/game-data/:server/:data_type/:user_id",
		"POST /harukiproxy/:server/:user_id/:data_type/upload",
		"POST /harukiproxy/v3/:server/:user_id/:data_type/upload",
		"POST /internal/upload/:server/:user_id/:data_type",
	}
	if !reflect.DeepEqual(large, want) {
		t.Fatalf("routes with the upload body limit:\n%s\nwant:\n%s", strings.Join(large, "\n"), strings.Join(want, "\n"))
	}
}

func TestAgentRequestsAreSmall(t *testing.T) {
	for _, path := range []string{"/api/agent/mcp", "/API/agent/mcp/", "/api/agent/mcp?x=1"} {
		var header fasthttp.RequestHeader
		header.SetMethod("POST")
		header.SetRequestURI(path)
		if limit := requestBodyLimit(&header, uploadBodyLimit(harukiConfig.Config{})); limit != 256<<10 {
			t.Errorf("%s: body limit %d", path, limit)
		}
	}
}

// A path that only looks like an upload route gets no large body either.
func TestLookalikesOfUploadRoutesTakeSmallBodies(t *testing.T) {
	uploadLimit := uploadBodyLimit(harukiConfig.Config{})
	for _, tc := range []struct {
		method, path string
		large        bool
	}{
		{"POST", "/api/manual/jp/1/suite/upload", true},
		{"POST", "/API/Manual/jp/1/suite/upload/", true},
		{"POST", "/api/harukiproxy/v3/jp/1/suite/upload?x=1", true},
		{"PATCH", "/api/manual/jp/1/suite/upload", false},
		{"DELETE", "/api/manual/jp/1/suite/upload", false},
		{"PUT", "/api/manual/jp/1/suite/upload", false},
		{"POST", "/api/manual/jp/1/suite/upload/more", false},
		{"POST", "/api/manual/jp/1/suite", false},
		{"POST", "/api/manual/jp//suite/upload", false},
		{"POST", "/api/manual/", false},
		{"POST", "/ios/script/a/b/upload", false},
		{"POST", "/unknown", false},
		{"PUT", "/api/agent/mcp", false},
		{"POST", "/api/agent/mcp/more", false},
	} {
		var header fasthttp.RequestHeader
		header.SetMethod(tc.method)
		header.SetRequestURI(tc.path)
		if limit := requestBodyLimit(&header, uploadLimit); (limit == uploadLimit) != tc.large || !tc.large && limit != defaultRequestBodyLimit {
			t.Errorf("%s %s: body limit %d", tc.method, tc.path, limit)
		}
	}
}
