package upload

import (
	"strings"
	"testing"
)

func TestAWSWAFHostAllowed(t *testing.T) {
	ok := []string{
		"awswaf.com",
		"010c771e147e.edge.captcha-sdk.awswaf.com",
		"a.b.token.awswaf.com",
		"X.AWSWAF.COM",
		"edge.captcha-sdk.awswaf.com:443",
	}
	for _, h := range ok {
		if !awsWAFHostAllowed(h) {
			t.Errorf("host %q should be allowed", h)
		}
	}
	bad := []string{
		"", "awswaf.com.evil.com", "evilawswaf.com", "notawswaf.com",
		"x.awswaf.com.attacker.com", "internal.service", "169.254.169.254",
		"localhost", "backend",
	}
	for _, h := range bad {
		if awsWAFHostAllowed(h) {
			t.Errorf("host %q must be refused (SSRF)", h)
		}
	}
}

const sampleCaptchaPage = "<!doctype html>\n" +
	"<script src=\"https://010c771e147e.edge.captcha-sdk.awswaf.com/010c771e147e/jsapi.js\" defer></script>\n" +
	"<div id=\"captcha\"></div>\n" +
	"<script>AwsWafCaptcha.renderCaptcha(document.getElementById(\"captcha\"), {\n" +
	"  apiKey: \"Px6SUXELV9JYrc/WRz7g==_1_1\",\n" +
	"  onSuccess: function(token){ location.href = \"myapp://captcha?token=\" + token; }\n" +
	"});</script>\n"

func TestParseCaptchaPage(t *testing.T) {
	data, err := parseCaptchaPage([]byte(sampleCaptchaPage))
	if err != nil {
		t.Fatalf("parseCaptchaPage: %v", err)
	}
	if data.APIKey != "Px6SUXELV9JYrc/WRz7g==_1_1" {
		t.Fatalf("apiKey = %q", data.APIKey)
	}
	if data.SDKURL != "https://010c771e147e.edge.captcha-sdk.awswaf.com/010c771e147e/jsapi.js" {
		t.Fatalf("SDK url = %q", data.SDKURL)
	}
	if _, err := parseCaptchaPage([]byte("<html>no key here</html>")); err == nil {
		t.Fatal("a page without apiKey must be rejected")
	}
}

func TestRelayPath(t *testing.T) {
	base := "/api/inherit/captcha/jp/awswaf/"
	got := relayPath(base, "https://010c771e147e.edge.captcha-sdk.awswaf.com/010c771e147e/jsapi.js?x=1")
	want := base + "010c771e147e.edge.captcha-sdk.awswaf.com/010c771e147e/jsapi.js?x=1"
	if got != want {
		t.Fatalf("relayPath = %q, want %q", got, want)
	}
	for _, bad := range []string{
		"http://010c771e147e.edge.captcha-sdk.awswaf.com/x", // not https
		"https://evil.com/x",            // not awswaf
		"https://awswaf.com.evil.com/x", // suffix trick
		"not a url at all %%%",
	} {
		if got := relayPath(base, bad); got != "" {
			t.Errorf("relayPath(%q) = %q, want empty", bad, got)
		}
	}
}

func TestRenderCaptchaPage(t *testing.T) {
	data := captchaPageData{
		APIKey: "Px6SUXELV9JYrc/WRz7g==_1_1",
		SDKURL: "https://010c771e147e.edge.captcha-sdk.awswaf.com/010c771e147e/jsapi.js",
	}
	base := "/api/inherit/captcha/jp/awswaf/"
	page, err := renderCaptchaPage(data, base, "/api/inherit/captcha/jp/token")
	if err != nil {
		t.Fatalf("renderCaptchaPage: %v", err)
	}
	s := string(page)
	wantContains := []string{
		"window.fetch=function",                                                 // fetch patched
		"XMLHttpRequest.prototype.open=function",                                // xhr patched
		base + "010c771e147e.edge.captcha-sdk.awswaf.com/010c771e147e/jsapi.js", // SDK via relay
		"\"Px6SUXELV9JYrc/WRz7g==_1_1\"",                                        // apiKey embedded
		"/api/inherit/captcha/jp/token",                                         // token endpoint
		"renderCaptcha(",                                                        // renders the official widget
	}
	for _, w := range wantContains {
		if !strings.Contains(s, w) {
			t.Errorf("rendered page missing %q", w)
		}
	}
	// A page whose SDK URL is not an AWS WAF URL is refused.
	if _, err := renderCaptchaPage(captchaPageData{APIKey: "k", SDKURL: "https://evil.com/jsapi.js"}, base, "/t"); err == nil {
		t.Fatal("a non-AWS-WAF SDK URL must be refused")
	}
}

func TestJSStringEscapes(t *testing.T) {
	got := jsString("a\"b<c>&</script>")
	for _, bad := range []string{"\"b<c", "</script>"} {
		if strings.Contains(got, bad) {
			t.Fatalf("jsString did not escape: %q contains %q", got, bad)
		}
	}
	if !strings.HasPrefix(got, "\"") || !strings.HasSuffix(got, "\"") {
		t.Fatalf("jsString not quoted: %q", got)
	}
}
