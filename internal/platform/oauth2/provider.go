package oauth2

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

const (
	ProviderHydra              = "hydra"
	defaultHydraRequestTimeout = 10 * time.Second
)

// HydraConfigOptions is copied by NewHydraConfig. Callers may freely reuse or
// mutate the input after construction without changing the resulting config.
type HydraConfigOptions struct {
	Provider           string
	PublicURL          string
	BrowserURL         string
	AdminURL           string
	ResourceAudience   string
	ClientID           string
	ClientSecret       string
	RequestTimeout     time.Duration
	PurgeRefreshGrants func(context.Context, string) error
	LockClientGrants   func(context.Context, string, bool) (func(), error)
	ConsentSubjects    func(context.Context, string, int) ([]string, error)
	GrantSubjects      func(context.Context, string) ([]string, error)
	Withdrawals        ConsentWithdrawals
}

// HydraConfig is an immutable, process-scoped view of Hydra endpoints and
// credentials. It is constructed by the composition root and explicitly passed
// to consumers instead of reading mutable global application configuration.
type HydraConfig struct {
	provider           string
	publicURL          string
	browserURL         string
	adminURL           string
	resourceAudience   string
	clientID           string
	clientSecret       string
	requestTimeout     time.Duration
	purgeRefreshGrants func(context.Context, string) error
	lockClientGrants   func(context.Context, string, bool) (func(), error)
	consentSubjects    func(context.Context, string, int) ([]string, error)
	grantSubjects      func(context.Context, string) ([]string, error)
	withdrawals        ConsentWithdrawals
	httpClient         *http.Client
	// noRedirectClient never follows redirects and keeps no cookies: the
	// device-approval chain inspects every Hydra Location itself and carries
	// its own per-approval cookie jar. It does not keep connections alive
	// either: net/http silently replays a GET that failed on a reused
	// connection, which would turn the chain's "final hop result unknown"
	// into a second, explicit answer (Hydra's 403 for a used verifier).
	noRedirectClient *http.Client
}

func NewHydraConfig(options HydraConfigOptions) *HydraConfig {
	provider := strings.ToLower(strings.TrimSpace(options.Provider))
	if provider == "" {
		provider = ProviderHydra
	}
	publicURL := strings.TrimSpace(options.PublicURL)
	browserURL := strings.TrimSpace(options.BrowserURL)
	if browserURL == "" {
		browserURL = publicURL
	}
	timeout := options.RequestTimeout
	if timeout <= 0 {
		timeout = defaultHydraRequestTimeout
	}
	return &HydraConfig{
		provider:           provider,
		publicURL:          publicURL,
		browserURL:         browserURL,
		adminURL:           strings.TrimSpace(options.AdminURL),
		resourceAudience:   strings.TrimRight(strings.TrimSpace(options.ResourceAudience), "/"),
		clientID:           strings.TrimSpace(options.ClientID),
		clientSecret:       options.ClientSecret,
		requestTimeout:     timeout,
		purgeRefreshGrants: options.PurgeRefreshGrants,
		lockClientGrants:   options.LockClientGrants,
		consentSubjects:    options.ConsentSubjects,
		grantSubjects:      options.GrantSubjects,
		withdrawals:        options.Withdrawals,
		httpClient:         &http.Client{Timeout: timeout, Transport: newPooledTransport()},
		noRedirectClient: &http.Client{
			Timeout:   timeout,
			Transport: newNoKeepAliveTransport(),
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// ErrGrantStoreNotConfigured means that Hydra's grants of a client can be neither
// deleted nor listed there because oauth2.hydra_grant_store_url is not set.
var ErrGrantStoreNotConfigured = errors.New("refresh grant store is not configured for Hydra")

func (c *HydraConfig) PurgeRefreshGrants(ctx context.Context, clientID string) error {
	if c == nil || c.purgeRefreshGrants == nil {
		return ErrGrantStoreNotConfigured
	}
	_, err := callHydraGrantStore(ctx, hydraGrantPurgeTimeout, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, c.purgeRefreshGrants(ctx, clientID)
	})
	return err
}

func (c *HydraConfig) LockClientGrants(ctx context.Context, clientID string, exclusive bool) (func(), error) {
	if c == nil || c.lockClientGrants == nil {
		return func() {}, nil
	}
	return c.lockClientGrants(ctx, clientID, exclusive)
}

var ErrConsentIndexUnavailable = errors.New("consent subject index unavailable for Hydra")

func (c *HydraConfig) ListConsentSubjects(ctx context.Context, clientID string, limit int) ([]string, error) {
	if c == nil || c.consentSubjects == nil {
		return nil, ErrConsentIndexUnavailable
	}
	return callHydraGrantStore(ctx, hydraGrantListTimeout, func(ctx context.Context) ([]string, error) {
		return c.consentSubjects(ctx, clientID, limit)
	})
}

// ListGrantSubjects lists every subject that a revocation of the client has to name
// (see NewHydraGrantSubjectLister).
func (c *HydraConfig) ListGrantSubjects(ctx context.Context, clientID string) ([]string, error) {
	if c == nil || c.grantSubjects == nil {
		return nil, ErrGrantStoreNotConfigured
	}
	return callHydraGrantStore(ctx, hydraGrantListTimeout, func(ctx context.Context) ([]string, error) {
		return c.grantSubjects(ctx, clientID)
	})
}

func (c *HydraConfig) ProtectClientGrants() bool { return c != nil && c.lockClientGrants != nil }

func (c *HydraConfig) Provider() string {
	if c == nil || c.provider == "" {
		return ProviderHydra
	}
	return c.provider
}

func (c *HydraConfig) Enabled() bool {
	return c.Provider() == ProviderHydra
}

func (c *HydraConfig) PublicEndpoint(endpointPath string) (string, error) {
	if c == nil {
		return "", fmt.Errorf("hydra config is not initialized")
	}
	return buildHydraEndpoint(c.publicURL, endpointPath)
}

func (c *HydraConfig) BrowserEndpoint(endpointPath string) (string, error) {
	if c == nil {
		return "", fmt.Errorf("hydra config is not initialized")
	}
	return buildHydraEndpoint(c.browserURL, endpointPath)
}

func (c *HydraConfig) AdminEndpoint(endpointPath string) (string, error) {
	if c == nil {
		return "", fmt.Errorf("hydra config is not initialized")
	}
	return buildHydraEndpoint(c.adminURL, endpointPath)
}

func (c *HydraConfig) ClientCredentials() (string, string) {
	if c == nil {
		return "", ""
	}
	return c.clientID, c.clientSecret
}

func (c *HydraConfig) RequestTimeout() time.Duration {
	if c == nil || c.requestTimeout <= 0 {
		return defaultHydraRequestTimeout
	}
	return c.requestTimeout
}

// Do uses the single timeout-configured client owned by this immutable config.
// http.Client is safe for concurrent use and should be reused across requests.
func (c *HydraConfig) Do(req *http.Request) (*http.Response, error) {
	if c == nil || c.httpClient == nil {
		return nil, fmt.Errorf("hydra config is not initialized")
	}
	return c.httpClient.Do(req)
}

// DoWithoutRedirect sends req without following redirects (a 3xx is returned
// as is) and without any cookie jar. The device-approval chain uses it for
// Hydra's public browser endpoints, whose Location headers it validates hop by
// hop instead of following them.
func (c *HydraConfig) DoWithoutRedirect(req *http.Request) (*http.Response, error) {
	if c == nil || c.noRedirectClient == nil {
		return nil, fmt.Errorf("hydra config is not initialized")
	}
	return c.noRedirectClient.Do(req)
}

// newPooledTransport keeps the connections of parallel requests open. net/http keeps
// 2 per host by default, so a scan with 8 workers over tens of thousands of subjects
// would open a new connection for most requests, until no local port is left.
func newPooledTransport() http.RoundTripper {
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return http.DefaultTransport
	}
	clone := transport.Clone()
	clone.MaxIdleConnsPerHost = 16
	return clone
}

func newNoKeepAliveTransport() http.RoundTripper {
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return &http.Transport{DisableKeepAlives: true}
	}
	clone := transport.Clone()
	clone.DisableKeepAlives = true
	return clone
}

func buildHydraEndpoint(baseURL, endpointPath string) (string, error) {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		return "", fmt.Errorf("hydra base URL is not configured")
	}
	parsedBase, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("invalid hydra base URL: %w", err)
	}
	if parsedBase.Scheme == "" || parsedBase.Host == "" {
		return "", fmt.Errorf("invalid hydra base URL")
	}

	cleanPath := endpointPath
	if cleanPath == "" {
		cleanPath = "/"
	}
	if !strings.HasPrefix(cleanPath, "/") {
		cleanPath = "/" + cleanPath
	}

	basePath := strings.TrimRight(parsedBase.EscapedPath(), "/")
	if basePath == "" {
		parsedBase.Path = cleanPath
		return parsedBase.String(), nil
	}

	joined := path.Clean(strings.TrimRight(basePath, "/") + cleanPath)
	if !strings.HasPrefix(joined, "/") {
		joined = "/" + joined
	}
	parsedBase.Path = joined
	return parsedBase.String(), nil
}
