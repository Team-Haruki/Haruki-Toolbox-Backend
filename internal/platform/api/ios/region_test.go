package ios

import (
	"testing"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
)

func TestRegionForGameURL(t *testing.T) {
	previous := harukiConfig.Cfg.SekaiClient
	t.Cleanup(func() { harukiConfig.Cfg.SekaiClient = previous })
	// EN and CN have no host: an empty one must not match every URL.
	harukiConfig.Cfg.SekaiClient = harukiConfig.SekaiClientConfig{
		JPServerAPIHost: "jp.example.test",
		TWServerAPIHost: "tw-a.example.test", TWServerAPIHost2: " TW-B.example.test ",
		KRServerAPIHost: "kr.example.test",
	}
	for raw, want := range map[string]harukiUtils.SupportedDataUploadServer{
		"https://jp.example.test/api/suite/user/123":                                    "jp",
		"https://JP.example.test:443/api/suite/user/123":                                "jp",
		"jp.example.test/api/suite/user/123":                                            "jp",
		"https://tw-a.example.test/api/suite/user/123":                                  "tw",
		"https://tw-b.example.test/api/user/1/mysekai?isForceAllReloadOnlyMysekai=True": "tw",
		"https://kr.example.test/api/suite/user/123?isLogin=true":                       "kr",
		"https://unknown.example.test/api/suite/user/123":                               "",
		"https://unknown.example.test/api/suite/user/123?from=jp.example.test":          "",
		"https://jp.example.test.attacker.example/api/suite/user/123":                   "",
		"https://jp.example.test@unknown.example.test/api/suite/user/123":               "",
		"":                            "",
		"https:///api/suite/user/123": "",
	} {
		for range 20 {
			if got, ok := RegionForGameURL(raw); got != want || ok != (want != "") {
				t.Fatalf("%q = %q, %v, want %q", raw, got, ok, want)
			}
		}
	}
}
