package upload

import (
	"context"
	"fmt"
	"io"
	"net"
	stdhttp "net/http"
	"net/netip"
	urlpkg "net/url"
	"strings"
	"sync"
	"time"

	apiHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	dbManager "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	harukiVersion "github.com/Team-Haruki/Haruki-Toolbox-Backend/version"
)

const webhookCallbackTimeout = 10 * time.Second

var webhookIPAddrLookup = net.DefaultResolver.LookupIPAddr

var webhookBlockedPublicPrefixes = []netip.Prefix{
	// RFC 6598 shared address space is also used by Tailscale. Go's
	// net.IP.IsPrivate intentionally does not classify it as private, but a
	// webhook must never use it to reach services on the deployment overlay.
	netip.MustParsePrefix("100.64.0.0/10"), // NOSONAR -- deliberately blocked RFC 6598 range

	// Not public either: "this network", protocol assignments, benchmarks, and
	// reserved addresses with the broadcast one.
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	// These have an IPv4 address inside, which may be any of the above: NAT64
	// (for everybody and within one network), 6to4, Teredo, and the former
	// IPv4-compatible addresses.
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("::/96"),
}

// webhookSafeDialContext resolves the target host at connection time and dials
// only public IPs, defeating DNS-rebinding: validating the URL's DNS up front is
// not enough because the request re-resolves at dial time. The connection is
// pinned to an IP that was just re-checked here.
func webhookSafeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if ip := net.ParseIP(host); ip != nil {
		if isPrivateOrLocalIP(ip) {
			return nil, fmt.Errorf("blocked private webhook address %s", ip)
		}
		var dialer net.Dialer
		return dialer.DialContext(ctx, network, addr)
	}
	addrs, err := webhookIPAddrLookup(ctx, host)
	if err != nil || len(addrs) == 0 {
		return nil, fmt.Errorf("resolve webhook host %q: %w", host, err)
	}
	for _, a := range addrs {
		if isPrivateOrLocalIP(a.IP) {
			return nil, fmt.Errorf("blocked private webhook address %s", a.IP)
		}
	}
	var dialer net.Dialer
	var lastErr error
	for _, a := range addrs {
		conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(a.IP.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no dialable address for webhook host %q", host)
	}
	return nil, lastErr
}

// webhookCallbackHTTPClient is dedicated to user-supplied webhook callback URLs:
// SSRF-guarded dialer, no redirects, no internal proxy.
var webhookCallbackHTTPClient = &stdhttp.Client{
	Timeout: webhookCallbackTimeout,
	CheckRedirect: func(*stdhttp.Request, []*stdhttp.Request) error {
		return stdhttp.ErrUseLastResponse
	},
	Transport: &stdhttp.Transport{
		Proxy:                 nil,
		DialContext:           webhookSafeDialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: webhookCallbackTimeout,
		MaxIdleConns:          16,
	},
}

func doWebhookCallback(ctx context.Context, url string, headers map[string]string) (int, error) {
	req, err := stdhttp.NewRequestWithContext(ctx, stdhttp.MethodPost, url, nil)
	if err != nil {
		return 0, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if req.Header.Get("Authorization") != "" && req.URL.Scheme != "https" {
		return 0, fmt.Errorf("webhook authorization requires HTTPS")
	}
	resp, err := webhookCallbackHTTPClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer func(body io.ReadCloser) { _ = body.Close() }(resp.Body)
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	return resp.StatusCode, nil
}

func isHTTPSuccessStatus(statusCode int) bool {
	return statusCode >= 200 && statusCode < 300
}

func isWebhookCallbackHostAllowed(host string) bool {
	host = strings.TrimSpace(strings.ToLower(host))
	if host == "" {
		return false
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return !isPrivateOrLocalIP(ip)
	}
	return true
}

func isPrivateOrLocalIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	address, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	address = address.Unmap()
	for _, prefix := range webhookBlockedPublicPrefixes {
		if prefix.Contains(address) {
			return true
		}
	}
	return false
}

func ValidateWebhookCallbackURL(rawURL string) (string, bool) {
	trimmedURL := strings.TrimSpace(rawURL)
	parsed, err := urlpkg.Parse(trimmedURL)
	if err != nil {
		return "", false
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", false
	}
	if parsed.User != nil {
		return "", false
	}
	hostname := strings.TrimSpace(parsed.Hostname())
	if !isWebhookCallbackHostAllowed(hostname) {
		return "", false
	}
	if ip := net.ParseIP(hostname); ip == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		addrs, err := webhookIPAddrLookup(ctx, hostname)
		if err != nil || len(addrs) == 0 {
			return "", false
		}
		for _, addr := range addrs {
			if isPrivateOrLocalIP(addr.IP) {
				return "", false
			}
		}
	}
	return trimmedURL, true
}

// WebhookBearerNeededMessage refuses to move a stored bearer to another origin.
const WebhookBearerNeededMessage = "bearer must be entered again when the callback origin changes"

// SameWebhookOrigin reports whether both callback URLs have the same scheme,
// host and port. A stored bearer may only follow the callback within one
// origin: nobody can read it back, so an admin who points the endpoint
// elsewhere must not be able to have it sent there.
func SameWebhookOrigin(a, b string) bool {
	origin := func(raw string) string {
		u, err := urlpkg.Parse(strings.TrimSpace(raw))
		if err != nil || u.Host == "" {
			return ""
		}
		scheme, port := strings.ToLower(u.Scheme), u.Port()
		if port == "" {
			port = map[string]string{"http": "80", "https": "443"}[scheme]
		}
		return scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port)
	}
	first := origin(a)
	return first != "" && first == origin(b)
}

func (h *DataHandler) CallbackWebhookAPI(ctx context.Context, url, bearer string) {
	headers := map[string]string{
		"User-Agent": fmt.Sprintf("Haruki-Toolbox-Backend/%s", harukiVersion.Version),
	}
	if bearer != "" {
		headers["Authorization"] = "Bearer " + bearer
	}
	if validatedURL, ok := ValidateWebhookCallbackURL(url); ok {
		url = validatedURL
	} else {
		h.Logger.Warnf("Skipped webhook callback after URL validation failed")
		return
	}
	statusCode, err := doWebhookCallback(ctx, url, headers)
	if err != nil {
		// A transport error can include the entire URL, including credentials
		// supplied by the integration in its query or path.
		h.Logger.Errorf("Webhook callback request failed (%T)", err)
		return
	}
	if isHTTPSuccessStatus(statusCode) {
		h.Logger.Infof("Webhook callback succeeded")
	} else {
		h.Logger.Errorf("Webhook callback failed, status code: %d", statusCode)
	}
}

func parseWebhookCallback(cb any) (string, string, bool) {
	switch typed := cb.(type) {
	case map[string]any:
		rawURL, ok := typed["callback_url"]
		if !ok {
			return "", "", false
		}
		url, ok := rawURL.(string)
		if !ok || strings.TrimSpace(url) == "" {
			return "", "", false
		}
		validatedURL, ok := ValidateWebhookCallbackURL(url)
		if !ok {
			return "", "", false
		}
		bearer, _ := typed["bearer"].(string)
		if bearer == "" {
			if legacy, ok := typed["Bearer"].(string); ok {
				bearer = legacy
			}
		}
		return validatedURL, bearer, true
	case dbManager.WebhookCallback:
		if strings.TrimSpace(typed.CallbackURL) == "" {
			return "", "", false
		}
		validatedURL, ok := ValidateWebhookCallbackURL(typed.CallbackURL)
		if !ok {
			return "", "", false
		}
		return validatedURL, strings.TrimSpace(typed.Bearer), true
	case dbManager.OAuth2ClientWebhookCallback:
		if strings.TrimSpace(typed.CallbackURL) == "" {
			return "", "", false
		}
		validatedURL, ok := ValidateWebhookCallbackURL(typed.CallbackURL)
		if !ok {
			return "", "", false
		}
		return validatedURL, strings.TrimSpace(typed.Bearer), true
	default:
		return "", "", false
	}
}

func applyWebhookPlaceholders(rawURL string, userID int64, server utils.SupportedDataUploadServer, dataType utils.UploadDataType) string {
	url := strings.ReplaceAll(rawURL, "{user_id}", fmt.Sprint(userID))
	url = strings.ReplaceAll(url, "{server}", string(server))
	url = strings.ReplaceAll(url, "{data_type}", string(dataType))
	return url
}

// webhookLookupTimeout bounds the look at the registered webhooks, which the
// answer of an upload waits for.
const webhookLookupTimeout = time.Second

// registeredWebhooks tells from our own database whether an upload may have to be
// announced: to subscribers of the account, and to OAuth2 clients. Which clients
// the owner has consented to is for Hydra to say, so that is asked when the push
// runs. If the database cannot tell, the push is queued and finds out then.
func (h *DataHandler) registeredWebhooks(userID int64, server utils.SupportedDataUploadServer, dataType utils.UploadDataType, isPublicAPI bool) (public, oauth2 bool) {
	if h.WebhookAllowed == nil || h.DBManager == nil || h.DBManager.DB == nil {
		return false, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), webhookLookupTimeout)
	defer cancel()
	if isPublicAPI {
		registered, err := h.DBManager.DB.HasWebhookPushAPI(ctx, userID, string(server), string(dataType))
		public = registered || err != nil
	}
	if h.OAuth2WebhookAuthorizer != nil && h.OAuth2WebhookAuthorizer.Enabled() {
		registered, err := h.DBManager.DB.HasOAuth2ClientWebhooks(ctx)
		oauth2 = registered || err != nil
	}
	return public, oauth2
}

func (h *DataHandler) callPublicWebhook(
	ctx context.Context,
	userID int64,
	server utils.SupportedDataUploadServer,
	dataType utils.UploadDataType,
	original apiHelper.HarukiToolboxGameAccountPrivacySettings,
) {
	if h == nil || h.WebhookAllowed == nil || !h.WebhookAllowed(ctx) || h.DBManager == nil || h.DBManager.DB == nil {
		return
	}
	callbacks, err := h.DBManager.DB.GetWebhookPushAPI(ctx, userID, string(server), string(dataType))
	if err != nil || len(callbacks) == 0 {
		return
	}
	if !h.currentUploadPrivacy(ctx, original, userID, server).AllowsPublicAPI(dataType) {
		return
	}
	var wg sync.WaitGroup
	for _, cb := range callbacks {
		url, bearer, ok := parseWebhookCallback(cb)
		if !ok {
			h.Logger.Warnf("Skipped invalid webhook callback")
			continue
		}
		url = applyWebhookPlaceholders(url, userID, server, dataType)
		wg.Add(1)
		go func(u, b string) {
			defer wg.Done()
			harukiBackground.Guard("webhook callback", func() { h.CallbackWebhookAPI(ctx, u, b) })
		}(url, bearer)
	}
	wg.Wait()
}

func (h *DataHandler) CallOAuth2Webhook(
	ctx context.Context,
	userID int64,
	server utils.SupportedDataUploadServer,
	dataType utils.UploadDataType,
) {
	if h == nil || h.WebhookAllowed == nil || !h.WebhookAllowed(ctx) || h.DBManager == nil || h.DBManager.DB == nil || h.OAuth2WebhookAuthorizer == nil {
		return
	}
	if !h.OAuth2WebhookAuthorizer.Enabled() {
		return
	}
	// Hydra is asked only when some client has a callback to be told at.
	if registered, err := h.DBManager.DB.HasOAuth2ClientWebhooks(ctx); err != nil || !registered {
		if err != nil {
			h.Logger.Warnf("Failed to query OAuth2 webhook callbacks: %v", err)
		}
		return
	}

	owner, err := h.DBManager.DB.GetOAuth2WebhookOwnerForGameAccount(ctx, userID, string(server))
	if err != nil {
		if !dbManager.IsNotFound(err) {
			h.Logger.Warnf("Failed to query OAuth2 webhook owner: server=%s userID=%d err=%v", server, userID, err)
		}
		return
	}
	if owner == nil || owner.UserID == "" || owner.Banned {
		return
	}

	clientIDs, err := h.OAuth2WebhookAuthorizer.AuthorizedClientIDs(ctx, owner.UserID, owner.KratosIdentityID)
	if err != nil {
		h.Logger.Warnf("Failed to query OAuth2 consent sessions for webhook: owner=%s err=%v", owner.UserID, err)
		return
	}
	if len(clientIDs) == 0 {
		return
	}

	callbacks, err := h.DBManager.DB.GetOAuth2ClientWebhookCallbacks(ctx, clientIDs)
	if err != nil {
		h.Logger.Warnf("Failed to query OAuth2 webhook callbacks: owner=%s err=%v", owner.UserID, err)
		return
	}
	if len(callbacks) == 0 {
		return
	}

	var wg sync.WaitGroup
	for _, cb := range callbacks {
		url, bearer, ok := parseWebhookCallback(cb)
		if !ok {
			h.Logger.Warnf("Skipped invalid OAuth2 webhook callback")
			continue
		}
		url = applyWebhookPlaceholders(url, userID, server, dataType)
		wg.Add(1)
		go func(u, b string) {
			defer wg.Done()
			harukiBackground.Guard("webhook callback", func() { h.CallbackWebhookAPI(ctx, u, b) })
		}(url, bearer)
	}
	wg.Wait()
}

func (h *DataHandler) CallOAuth2WebhookAsync(userID int64, server utils.SupportedDataUploadServer, dataType utils.UploadDataType) {
	ctx, cancel := context.WithTimeout(context.Background(), webhookCallbackTimeout)
	defer cancel()
	h.CallOAuth2Webhook(ctx, userID, server, dataType)
}
