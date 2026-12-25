package upload

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"

	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsonvalue"
	dbManager "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

func testLogger() *harukiLogger.Logger {
	return harukiLogger.NewLogger("handler-test", "DEBUG", io.Discard)
}

func TestConvertToStatusCode(t *testing.T) {
	t.Parallel()

	logger := testLogger()
	tests := []struct {
		name string
		in   any
		want int
	}{
		{name: "float64", in: float64(404), want: 404},
		{name: "int64", in: int64(500), want: 500},
		{name: "uint32", in: uint32(201), want: 201},
		{name: "json number", in: jsonvalue.Number("503"), want: 503},
		{name: "unknown type", in: "not-status", want: 0},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := convertToStatusCode(tc.in, logger); got != tc.want {
				t.Fatalf("convertToStatusCode(%v) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

func TestConvertToInt64Pointer(t *testing.T) {
	t.Parallel()

	logger := testLogger()
	tests := []struct {
		name    string
		in      any
		wantNil bool
		want    int64
		wantErr string
	}{
		{name: "json number", in: jsonvalue.Number("123"), want: 123},
		{name: "string", in: "456", want: 456},
		{name: "float64", in: float64(789), want: 789},
		{name: "int64", in: int64(321), want: 321},
		{name: "uint64", in: uint64(654), want: 654},
		{name: "unsafe float64 user id", in: float64(9223372036854775000), wantNil: true, wantErr: "unsafe numeric userId"},
		{name: "uint64 too large", in: uint64(1 << 63), wantNil: true, wantErr: "too large"},
		{name: "negative string", in: "-1", wantNil: true},
		{name: "unsupported", in: true, wantNil: true},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := convertToInt64Pointer(tc.in, logger)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("convertToInt64Pointer(%v) error = %v, want containing %q", tc.in, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("convertToInt64Pointer(%v) returned unexpected error: %v", tc.in, err)
			}
			if tc.wantNil {
				if got != nil {
					t.Fatalf("convertToInt64Pointer(%v) should be nil, got %d", tc.in, *got)
				}
				return
			}
			if got == nil {
				t.Fatalf("convertToInt64Pointer(%v) = nil, want %d", tc.in, tc.want)
			}
			if *got != tc.want {
				t.Fatalf("convertToInt64Pointer(%v) = %d, want %d", tc.in, *got, tc.want)
			}
		})
	}
}

func TestExtractUserIDWithExpectedRepairsUnsafeRoundedFloat(t *testing.T) {
	t.Parallel()

	logger := testLogger()
	expected := int64(9223372036854775000)
	data := map[string]any{
		"userGamedata": map[string]any{
			"userId": float64(expected),
		},
	}

	parsed, err := extractUserIDFromGameDataWithExpected(data, &expected, logger)
	if err != nil {
		t.Fatalf("extractUserIDFromGameDataWithExpected returned error: %v", err)
	}
	if parsed.Value == nil || *parsed.Value != expected {
		t.Fatalf("parsed userId = %v, want %d", parsed.Value, expected)
	}
	gameData := data["userGamedata"].(map[string]any)
	if got, ok := gameData["userId"].(int64); !ok || got != expected {
		t.Fatalf("repaired userId = %T %[1]v, want int64 %d", gameData["userId"], expected)
	}
	if got := gameData["userIdString"]; got != "9223372036854775000" {
		t.Fatalf("userIdString = %v", got)
	}
}

func TestExtractUserIDWithExpectedRejectsMismatchedUnsafeFloat(t *testing.T) {
	t.Parallel()

	logger := testLogger()
	expected := int64(9223372036854775000)
	mismatchedExpected := expected - 1_000_000
	data := map[string]any{
		"userGamedata": map[string]any{
			"userId": float64(expected),
		},
	}

	_, err := extractUserIDFromGameDataWithExpected(data, &mismatchedExpected, logger)
	if err == nil || !strings.Contains(err.Error(), "unsafe numeric userId") {
		t.Fatalf("error = %v, want unsafe numeric userId", err)
	}
}

func TestParseWebhookCallback(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		in         map[string]any
		wantURL    string
		wantBearer string
		wantOK     bool
	}{
		{
			name:   "missing callback_url",
			in:     map[string]any{"bearer": "token"},
			wantOK: false,
		},
		{
			name:   "callback_url invalid type",
			in:     map[string]any{"callback_url": 123},
			wantOK: false,
		},
		{
			name:   "callback_url empty",
			in:     map[string]any{"callback_url": " "},
			wantOK: false,
		},
		{
			name:       "lowercase bearer",
			in:         map[string]any{"callback_url": "https://93.184.216.34", "bearer": "abc"},
			wantURL:    "https://93.184.216.34",
			wantBearer: "abc",
			wantOK:     true,
		},
		{
			name:       "legacy Bearer field fallback",
			in:         map[string]any{"callback_url": "https://93.184.216.34", "Bearer": "legacy"},
			wantURL:    "https://93.184.216.34",
			wantBearer: "legacy",
			wantOK:     true,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotURL, gotBearer, gotOK := parseWebhookCallback(tc.in)
			if gotOK != tc.wantOK {
				t.Fatalf("parseWebhookCallback ok = %v, want %v", gotOK, tc.wantOK)
			}
			if gotURL != tc.wantURL {
				t.Fatalf("parseWebhookCallback url = %q, want %q", gotURL, tc.wantURL)
			}
			if gotBearer != tc.wantBearer {
				t.Fatalf("parseWebhookCallback bearer = %q, want %q", gotBearer, tc.wantBearer)
			}
		})
	}
}

func TestParseWebhookCallbackSupportsOAuth2ClientWebhook(t *testing.T) {
	t.Parallel()

	gotURL, gotBearer, gotOK := parseWebhookCallback(dbManager.OAuth2ClientWebhookCallback{
		ClientID:    "client-a",
		CallbackURL: "https://93.184.216.34/oauth/{server}/{data_type}/{user_id}",
		Bearer:      "oauth-bearer",
	})
	if !gotOK {
		t.Fatalf("parseWebhookCallback returned ok=false")
	}
	if gotURL != "https://93.184.216.34/oauth/{server}/{data_type}/{user_id}" {
		t.Fatalf("url = %q", gotURL)
	}
	if gotBearer != "oauth-bearer" {
		t.Fatalf("bearer = %q, want oauth-bearer", gotBearer)
	}
}

func TestValidateWebhookCallbackURLRejectsResolvedPrivateIP(t *testing.T) {
	originalLookup := webhookIPAddrLookup
	webhookIPAddrLookup = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	defer func() {
		webhookIPAddrLookup = originalLookup
	}()

	if _, ok := ValidateWebhookCallbackURL("https://example.com/callback"); ok {
		t.Fatalf("expected callback URL resolving to loopback IP to be rejected")
	}
}

func TestValidateWebhookCallbackURLRejectsTailscaleAndCGNATAddresses(t *testing.T) {
	if _, ok := ValidateWebhookCallbackURL("https://100.64.0.1/callback"); ok {
		t.Fatal("expected direct RFC 6598 callback address to be rejected")
	}

	originalLookup := webhookIPAddrLookup
	webhookIPAddrLookup = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("100.100.100.100")}}, nil
	}
	defer func() {
		webhookIPAddrLookup = originalLookup
	}()

	if _, ok := ValidateWebhookCallbackURL("https://tailnet-host.example/callback"); ok {
		t.Fatal("expected hostname resolving into RFC 6598 space to be rejected")
	}
	if _, err := webhookSafeDialContext(context.Background(), "tcp", "tailnet-host.example:443"); err == nil || !strings.Contains(err.Error(), "blocked private webhook address") {
		t.Fatalf("dial-time RFC 6598 validation error = %v, want blocked address", err)
	}
}

// An address that is not public is refused as a literal, as the answer of a
// lookup, and again when the connection is made.
func TestWebhookRefusesEveryAddressThatIsNotPublic(t *testing.T) {
	originalLookup := webhookIPAddrLookup
	defer func() { webhookIPAddrLookup = originalLookup }()
	resolved := ""
	webhookIPAddrLookup = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}, {IP: net.ParseIP(resolved)}}, nil
	}
	for _, address := range []string{
		"0.0.0.0", "0.1.2.3", "10.1.2.3", "100.64.0.1", "127.0.0.1", "127.255.0.1", "169.254.1.1", "172.16.0.1", "192.168.0.1",
		"192.0.0.1", "192.0.0.255", "198.18.0.1", "198.19.255.254", "224.0.0.1", "240.0.0.1", "255.255.255.255",
		"::", "::1", "fe80::1", "fc00::1", "ff02::1", "::ffff:10.1.2.3", "::ffff:198.18.0.1", "64:ff9b::a01:203", "2002:a01:203::1",
		"64:ff9b:1::a01:203", "64:ff9b:1:ffff:ffff::1", "2001::1", "2001:0:a01:203::1", "::10.1.2.3", "::5db8:d822",
	} {
		if isWebhookCallbackHostAllowed(address) {
			t.Errorf("%s is allowed as a host", address)
		}
		if _, err := webhookSafeDialContext(t.Context(), "tcp", net.JoinHostPort(address, "443")); err == nil || !strings.Contains(err.Error(), "blocked private webhook address") {
			t.Errorf("dialing %s: %v", address, err)
		}
		resolved = address
		if _, ok := ValidateWebhookCallbackURL("https://callback.example/"); ok {
			t.Errorf("a name for %s is allowed", address)
		}
		if _, err := webhookSafeDialContext(t.Context(), "tcp", "callback.example:443"); err == nil || !strings.Contains(err.Error(), "blocked private webhook address") {
			t.Errorf("dialing a name for %s: %v", address, err)
		}
	}
	// The neighbours of the refused ranges are public.
	for _, address := range []string{
		"1.0.0.1", "93.184.216.34", "100.63.255.255", "100.128.0.1", "191.255.255.255", "192.0.1.1", "198.17.255.255", "198.20.0.1", "223.255.255.254",
		"64:ff9a::1", "64:ff9b:2::1", "::1:0:0", "2001:1::1", "2001:4860:4860::8888", "2003::1", "2606:4700::1111",
	} {
		if !isWebhookCallbackHostAllowed(address) {
			t.Errorf("%s is refused", address)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A callback goes to the address that was checked, with its credential, and
// nowhere else: a redirect is an answer like any other.
func TestWebhookDoesNotFollowRedirects(t *testing.T) {
	original := webhookCallbackHTTPClient
	defer func() { webhookCallbackHTTPClient = original }()
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		var asked []string
		client := *original
		client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			asked = append(asked, r.URL.String())
			response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody, Request: r}
			if len(asked) == 1 {
				response.StatusCode = status
				response.Header.Set("Location", "https://elsewhere.example/")
			}
			return response, nil
		})
		webhookCallbackHTTPClient = &client
		got, err := doWebhookCallback(t.Context(), "https://callback.example/", map[string]string{"Authorization": "Bearer partner"})
		if err != nil || got != status || len(asked) != 1 {
			t.Errorf("%d: answered %d, %v, asked %v", status, got, err, asked)
		}
	}
}

func TestWebhookSafeDialRejectsLiteralTailscaleAndCGNATAddress(t *testing.T) {
	_, err := webhookSafeDialContext(context.Background(), "tcp", "100.100.100.100:443")
	if err == nil || !strings.Contains(err.Error(), "blocked private webhook address") {
		t.Fatalf("literal dial-time RFC 6598 validation error = %v, want blocked address", err)
	}
}

func TestValidateWebhookCallbackURLAcceptsResolvedPublicIP(t *testing.T) {
	originalLookup := webhookIPAddrLookup
	webhookIPAddrLookup = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
	}
	defer func() {
		webhookIPAddrLookup = originalLookup
	}()

	if got, ok := ValidateWebhookCallbackURL("https://example.com/callback"); !ok || got != "https://example.com/callback" {
		t.Fatalf("ValidateWebhookCallbackURL returned (%q, %v), want (%q, true)", got, ok, "https://example.com/callback")
	}
}

func TestValidateWebhookCallbackURLPreservesPathPlaceholders(t *testing.T) {
	t.Parallel()

	rawURL := "https://93.184.216.34/webhook/{server}/{data_type}/{user_id}"
	if got, ok := ValidateWebhookCallbackURL(rawURL); !ok || got != rawURL {
		t.Fatalf("ValidateWebhookCallbackURL returned (%q, %v), want (%q, true)", got, ok, rawURL)
	}
}

func TestValidateJPENImagePath(t *testing.T) {
	t.Parallel()

	valid := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef/abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	if err := validateJPENImagePath(valid, harukiUtils.SupportedDataUploadServerJP); err != nil {
		t.Fatalf("validateJPENImagePath(valid) returned error: %v", err)
	}
	if err := validateJPENImagePath("not-valid", harukiUtils.SupportedDataUploadServerEN); err == nil {
		t.Fatalf("validateJPENImagePath should fail on invalid pattern")
	}
}

func TestValidateUserIDMatch(t *testing.T) {
	t.Parallel()

	expected := int64(100)
	same := int64(100)
	different := int64(101)

	if err := validateUserIDMatch(&expected, &same, harukiUtils.UploadDataTypeSuite); err != nil {
		t.Fatalf("validateUserIDMatch should pass when IDs match: %v", err)
	}
	if err := validateUserIDMatch(&expected, &different, harukiUtils.UploadDataTypeSuite); err == nil {
		t.Fatalf("validateUserIDMatch should fail on suite user mismatch")
	}
	if err := validateUserIDMatch(&expected, &different, harukiUtils.UploadDataTypeMysekai); err != nil {
		t.Fatalf("validateUserIDMatch should ignore mismatch for mysekai: %v", err)
	}
}

func TestValidateSuiteData(t *testing.T) {
	t.Parallel()

	if err := validateSuiteData(map[string]any{"userGamedata": map[string]any{}}); err != nil {
		t.Fatalf("validateSuiteData should accept userGamedata: %v", err)
	}
	if err := validateSuiteData(map[string]any{"userProfile": map[string]any{}}); err != nil {
		t.Fatalf("validateSuiteData should accept userProfile: %v", err)
	}
	if err := validateSuiteData(map[string]any{"other": true}); err == nil {
		t.Fatalf("validateSuiteData should fail when both userGamedata and userProfile are missing")
	}
}

func TestExtractBirthdayPartyData(t *testing.T) {
	t.Parallel()

	harvestMaps := []any{map[string]any{"partyId": 1}}
	in := map[string]any{
		"updatedResources": map[string]any{
			"userMysekaiHarvestMaps": harvestMaps,
			"otherField":             "ignored",
		},
	}
	out := extractBirthdayPartyData(in)

	updated, ok := out["updatedResources"].(map[string]any)
	if !ok {
		t.Fatalf("updatedResources should be a map, got %T", out["updatedResources"])
	}
	if got := updated["userMysekaiHarvestMaps"]; got == nil {
		t.Fatalf("userMysekaiHarvestMaps should be present in extracted payload")
	}
	if _, ok := updated["otherField"]; ok {
		t.Fatalf("other fields should be stripped from extracted payload")
	}
}
