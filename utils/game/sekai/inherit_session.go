package sekai

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"time"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	harukiHttp "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/http"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/redact"

	"github.com/google/uuid"
)

// InheritSession is one account-transfer conversation with a JP or EN game
// server. It owns the HTTP client, the request headers (cookies, app version,
// session token) and the game user ID once known, and exposes the transfer as
// ordered steps the caller drives one at a time:
//
//	Bootstrap -> Preview -> Execute -> Login -> IssueInheritCode
//	          -> FetchSuite -> RefreshHome -> FetchMysekai
//
// A re-issue from a stored credential skips Preview and Execute:
//
//	Bootstrap -> Login -> IssueInheritCode
//
// The session never logs. Each network call is reported to the Progress sink
// (a sub-step name plus running/done/failed), and every error it returns has
// the inherit ID, the passwords it was given and the game user ID scrubbed.
type InheritSession struct {
	region    inheritRegion
	cryptor   ServerCryptor
	api       string
	version   string
	jwtSecret string
	headers   map[string]string
	http      *harukiHttp.Client
	// callTime is how long one call may take from the request to the end of
	// its answer, and downloadTime the same for the account's data.
	callTime     time.Duration
	downloadTime time.Duration
	pacing       InheritPacing
	progress     Progress

	userID     int64
	credential string
	loginBonus bool
	// fileData and fileAsset are the data and asset versions the version
	// file gave when it was last read (see refreshVersions).
	fileData    string
	fileAsset   string
	versionRead bool
	previewedAt time.Time
	executedAt  time.Time
	// wafToken is the AWS WAF CAPTCHA token sent in x-aws-waf-token on every
	// game API call ("none" when empty), set by the job layer from the shared
	// per-server token; see inherit_captcha.go.
	wafToken string
	// secrets are scrubbed verbatim from every error; maskedIDs are replaced
	// with a per-process fingerprint.
	secrets []string
}

// InheritSessionConfig builds an InheritSession. NewInheritSessionConfig fills
// it from the loaded configuration; tests point API, VersionURL and CookieURL
// at a local server.
type InheritSessionConfig struct {
	Server     harukiUtils.SupportedInheritUploadServer
	Cryptor    ServerCryptor
	API        string
	VersionURL string
	// CookieURL overrides the region's signature endpoint (JP only).
	CookieURL        string
	Headers          map[string]string
	Proxy            string
	InheritJWTSecret string
	// Pacing sets the pauses; unset (zero) fields keep the defaults.
	Pacing   InheritPacing
	Progress Progress
}

// InheritCode is a transfer code: the ID the game shows and the password the
// user chose for it.
type InheritCode struct {
	InheritID string
	Password  string
}

// InheritPreview is what the non-executing inherit call reveals about the
// account before anything is transferred.
type InheritPreview struct {
	UserID      int64
	Name        string
	Rank        int64
	Restriction *TransferRestriction
}

// TransferRestriction mirrors the game's UserRestrictInfo
// (userEventDeviceTransferRestrict): during some events a transfer is limited.
type TransferRestriction struct {
	IsRestrictDeviceTransfer bool
	RestrictEndAt            int64
	RestTransferCount        int64
	IsWorldBloomChapter      bool
	RestrictRank             int64
	GameCharacterID          int64
}

// inheritRegion holds the few things that differ between JP and EN.
type inheritRegion struct {
	server harukiUtils.SupportedInheritUploadServer
	// cookieURL is the signed-cookie endpoint fetched before anything else;
	// empty means the region needs no cookies.
	cookieURL string
	// inheritQuery is appended to the inherit path after isExecuteInherit.
	inheritQuery string
	// suiteQuery is appended to the first suite request.
	suiteQuery string
	// wafCaptcha marks a region whose inherit endpoints (/api/inherit/user/…,
	// the checking and the executing call) sit behind the AWS WAF CAPTCHA.
	wafCaptcha bool
}

var inheritRegions = map[harukiUtils.SupportedInheritUploadServer]inheritRegion{
	ServerJP: {server: ServerJP, cookieURL: "https://issue.sekai.colorfulpalette.org/api/signature", suiteQuery: "?isLogin=true", wafCaptcha: true},
	ServerEN: {server: ServerEN, inheritQuery: "&isAdult=True&tAge=16"},
}

const (
	ServerJP harukiUtils.SupportedInheritUploadServer = "jp"
	ServerEN harukiUtils.SupportedInheritUploadServer = "en"

	// sessionHTTPTimeout is for a call whose answer is small. The answer
	// with the account's data has megabytes that cross the border: the game
	// begins it at once, but its end can come later than 15 s on a slow
	// evening. Giving up there leaves the user with a transfer that is done
	// and no data, so that answer gets sessionDownloadTimeout. The job's own
	// limit for the phase ends either of them earlier.
	sessionHTTPTimeout     = 15 * time.Second
	sessionDownloadTimeout = 60 * time.Second
	bootstrapAttempts      = 2

	headerSessionToken   = "X-Session-Token"
	headerLoginBonus     = "X-Login-Bonus-Status"
	headerRequestID      = "X-Request-Id"
	headerInheritIDToken = "x-inherit-id-verify-token"
)

var newRequestID = uuid.NewString

// NewInheritSessionConfig builds the session configuration for server from
// the sekai_client configuration and the outbound proxy.
func NewInheritSessionConfig(cfg harukiConfig.SekaiClientConfig, proxy string, server harukiUtils.SupportedInheritUploadServer, cryptor ServerCryptor, pacing InheritPacing, progress Progress) (InheritSessionConfig, error) {
	out := InheritSessionConfig{Server: server, Cryptor: cryptor, Proxy: proxy, Pacing: pacing, Progress: progress}
	switch server {
	case ServerJP:
		out.API = fmt.Sprintf("https://%s/api", cfg.JPServerAPIHost)
		out.VersionURL = cfg.JPServerAppVersionUrl
		out.Headers = cfg.JPServerInheritClientHeaders
		out.InheritJWTSecret = cfg.JPServerInheritToken
	case ServerEN:
		out.API = fmt.Sprintf("https://%s/api", cfg.ENServerAPIHost)
		out.VersionURL = cfg.ENServerAppVersionUrl
		out.Headers = cfg.ENServerInheritClientHeaders
		out.InheritJWTSecret = cfg.ENServerInheritToken
	default:
		return InheritSessionConfig{}, fmt.Errorf("%w: %s", ErrInvalidServer, server)
	}
	return out, nil
}

// NewInheritSession returns a session for cfg.Server.
func NewInheritSession(cfg InheritSessionConfig) (*InheritSession, error) {
	region, ok := inheritRegions[cfg.Server]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrInvalidServer, cfg.Server)
	}
	if cfg.CookieURL != "" && region.cookieURL != "" {
		region.cookieURL = cfg.CookieURL
	}
	headers := make(map[string]string, len(cfg.Headers)+6)
	maps.Copy(headers, cfg.Headers)
	return &InheritSession{
		region:    region,
		cryptor:   cfg.Cryptor,
		api:       cfg.API,
		version:   cfg.VersionURL,
		jwtSecret: cfg.InheritJWTSecret,
		headers:   headers,
		// The client's own limit is the longest one; within bounds each call.
		http:         harukiHttp.NewClient(cfg.Proxy, sessionDownloadTimeout),
		callTime:     sessionHTTPTimeout,
		downloadTime: sessionDownloadTimeout,
		pacing:       cfg.Pacing.withDefaults(),
		progress:     cfg.Progress,
	}, nil
}

// UserID is the game user ID, known after Preview or given to Login.
func (s *InheritSession) UserID() int64 { return s.userID }

// AddSecrets registers values that must never appear in an error the session
// returns (a password it does not otherwise see, for example).
func (s *InheritSession) AddSecrets(values ...string) {
	for _, v := range values {
		if v != "" {
			s.secrets = append(s.secrets, v)
		}
	}
}

// call sends one game API request. A non-200 answer returns its body and
// status together with an *APIError; a transport failure is an *APIError with
// StatusCode 0. The path and any transport error are redacted here, where the
// exact secret values are known.
func (s *InheritSession) call(ctx context.Context, method, path string, body []byte, extra map[string]string) ([]byte, int, error) {
	return s.send(ctx, s.callTime, method, path, body, extra)
}

// download is call for the answers that carry the account's data.
func (s *InheritSession) download(ctx context.Context, method, path string, body []byte) ([]byte, int, error) {
	return s.send(ctx, s.downloadTime, method, path, body, nil)
}

// within returns ctx with the end that a call of the given length has.
func within(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	if limit <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, limit)
}

func (s *InheritSession) send(ctx context.Context, limit time.Duration, method, path string, body []byte, extra map[string]string) ([]byte, int, error) {
	ctx, cancel := within(ctx, limit)
	defer cancel()
	headers := make(map[string]string, len(s.headers)+len(extra)+2)
	maps.Copy(headers, s.headers)
	maps.Copy(headers, extra)
	headers[headerRequestID] = newRequestID()
	headers[headerWAFToken] = s.wafTokenHeader()

	status, respHeaders, respBody, err := s.http.Request(ctx, method, s.api+path, headers, body, harukiHttp.MaxResponse(s.cryptor.MaxDocumentBytes()))
	if err != nil {
		return nil, 0, NewAPIError(s.redactText(path), method, 0, "request failed", s.redactError(err))
	}
	if status != 200 {
		if isCaptchaChallenge(status, respHeaders) {
			return respBody, status, fmt.Errorf("%w: %w", ErrCaptchaRequired, NewAPIError(s.redactText(path), method, status, "captcha required", nil))
		}
		return respBody, status, NewAPIError(s.redactText(path), method, status, "non-200 response", nil)
	}
	if st := respHeaders[headerSessionToken]; st != "" {
		s.headers[headerSessionToken] = st
	}
	if respHeaders[headerLoginBonus] == "true" {
		s.loginBonus = true
	}
	return respBody, status, nil
}

// unpack decrypts a game response that must be a map.
func (s *InheritSession) unpack(body []byte) (map[string]any, error) {
	v, err := s.cryptor.Unpack(body, harukiUtils.SupportedDataUploadServer(s.region.server))
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("unexpected response type %T", v)
	}
	return m, nil
}

func (s *InheritSession) pack(v any) ([]byte, error) {
	return s.cryptor.Pack(v, harukiUtils.SupportedDataUploadServer(s.region.server))
}

func (s *InheritSession) maskedIDs() []string {
	if s.userID <= 0 {
		return nil
	}
	return []string{strconv.FormatInt(s.userID, 10)}
}

func (s *InheritSession) redactText(text string) string {
	return redact.MaskIDs(redact.Text(text, s.secrets...), s.maskedIDs()...)
}

func (s *InheritSession) redactError(err error) error {
	return redact.IDsInError(redact.Error(err, s.secrets...), s.maskedIDs()...)
}

// RedactError scrubs err with everything this session knows to be secret, for
// callers that build their own error messages from session results.
func (s *InheritSession) RedactError(err error) error {
	if err == nil {
		return nil
	}
	return s.redactError(err)
}

func userPath(format string, userID int64) string {
	return fmt.Sprintf(format, strconv.FormatInt(userID, 10))
}
