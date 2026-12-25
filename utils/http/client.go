package http

import (
	"bytes"
	"context"
	"fmt"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsoncodec"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	"io"
	stdhttp "net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-resty/resty/v2"
)

const (
	defaultRequestTimeout = 15 * time.Second
	// defaultMaxResponse is plenty for everything but game data.
	defaultMaxResponse = 1 << 20
	maxRedirects       = 10
)

// Option changes how one request is sent.
type Option func(*options)

type options struct {
	anyHost     bool
	maxResponse int
}

// AnyHost follows redirects to every host. It is only for requests that carry no
// credentials, neither in a header nor in the body.
func AnyHost() Option { return func(o *options) { o.anyHost = true } }

// MaxResponse fails the request when its answer is longer than bytes.
func MaxResponse(bytes int) Option { return func(o *options) { o.maxResponse = bytes } }

type anyHostKey struct{}

// SameHostRedirects follows a redirect that stays on the host, where the
// credentials of the request belong, and returns any other one as the answer. Go
// itself takes only the standard headers off a request that leaves for another
// host, not X-Session-Token and the like, and sends the body of a 307 or 308 again.
func SameHostRedirects(req *stdhttp.Request, via []*stdhttp.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	if req.Context().Value(anyHostKey{}) == nil && !sameHost(via[0].URL, req.URL) {
		return stdhttp.ErrUseLastResponse
	}
	return nil
}

func sameHost(from, to *url.URL) bool {
	if !strings.EqualFold(from.Hostname(), to.Hostname()) {
		return false
	}
	return from.Scheme == to.Scheme && from.Port() == to.Port() || from.Scheme == "http" && to.Scheme == "https"
}

type Client struct {
	Proxy   string
	Timeout time.Duration
	client  *resty.Client
}

func NewClient(proxy string, timeout time.Duration) *Client {
	client := &Client{Proxy: proxy, Timeout: timeout}
	if err := client.init(); err != nil {
		harukiLogger.Errorf("Failed to initialize HTTP client: %v", err)
	}
	return client
}

func (c *Client) init() error {
	if c.client != nil {
		return nil
	}
	c.client = jsoncodec.ConfigureResty(resty.New()).SetRedirectPolicy(resty.RedirectPolicyFunc(SameHostRedirects))
	timeout := c.Timeout
	if timeout == 0 {
		timeout = defaultRequestTimeout
	}
	c.client.SetTimeout(timeout)
	if c.Proxy != "" {
		c.client.SetProxy(c.Proxy)
	}
	return nil
}

// Request sends one request. It follows redirects on the same host only, and the
// answer may be 1 MiB long, unless opts say otherwise.
func (c *Client) Request(ctx context.Context, method, uri string, headers map[string]string, body []byte, opts ...Option) (int, map[string]string, []byte, error) {
	statusCode, respHeaders, respBody, err := c.RequestWithHeaders(ctx, method, uri, headers, body, opts...)
	if err != nil {
		return 0, nil, nil, err
	}
	return statusCode, flattenHeaders(respHeaders), respBody, nil
}

func (c *Client) RequestNoRedirect(ctx context.Context, method, uri string, headers map[string]string, body []byte) (int, map[string]string, []byte, error) {
	statusCode, respHeaders, respBody, err := c.requestRaw(ctx, method, uri, headers, body, true)
	if err != nil {
		return 0, nil, nil, err
	}
	return statusCode, flattenHeaders(respHeaders), respBody, nil
}

// RequestWithHeaders is Request that returns every value of a header.
func (c *Client) RequestWithHeaders(ctx context.Context, method, uri string, headers map[string]string, body []byte, opts ...Option) (int, map[string][]string, []byte, error) {
	if c.client == nil {
		if err := c.init(); err != nil {
			return 0, nil, nil, fmt.Errorf("failed to initialize client: %w", err)
		}
	}
	o := options{maxResponse: defaultMaxResponse}
	for _, opt := range opts {
		opt(&o)
	}
	if o.anyHost {
		ctx = context.WithValue(ctx, anyHostKey{}, true)
	}
	req := c.client.R().
		SetContext(ctx).
		SetHeaders(headers).
		SetResponseBodyLimit(o.maxResponse)
	if len(body) > 0 {
		req.SetBody(body)
	}
	resp, err := req.Execute(method, uri)
	if err != nil {
		return 0, nil, nil, err
	}
	respHeaders := cloneHeaders(resp.Header())
	return resp.StatusCode(), respHeaders, resp.Body(), nil
}

func (c *Client) requestRaw(ctx context.Context, method, uri string, headers map[string]string, body []byte, disableRedirects bool) (int, map[string][]string, []byte, error) {
	if c.client == nil {
		if err := c.init(); err != nil {
			return 0, nil, nil, fmt.Errorf("failed to initialize client: %w", err)
		}
	}

	req, err := stdhttp.NewRequestWithContext(ctx, method, uri, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, err
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}

	baseClient := c.client.GetClient()
	rawClient := &stdhttp.Client{
		Transport: baseClient.Transport,
		Timeout:   baseClient.Timeout,
	}
	if disableRedirects {
		rawClient.CheckRedirect = func(req *stdhttp.Request, via []*stdhttp.Request) error {
			return stdhttp.ErrUseLastResponse
		}
	}

	resp, err := rawClient.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func(body io.ReadCloser) {
		_ = body.Close()
	}(resp.Body)

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, nil, err
	}
	return resp.StatusCode, cloneHeaders(resp.Header), respBody, nil
}

func flattenHeaders(headers map[string][]string) map[string]string {
	respHeaders := make(map[string]string, len(headers))
	for k, values := range headers {
		if len(values) == 0 {
			continue
		}
		respHeaders[k] = values[0]
	}
	return respHeaders
}

func cloneHeaders(headers map[string][]string) map[string][]string {
	respHeaders := make(map[string][]string, len(headers))
	for k, values := range headers {
		if len(values) == 0 {
			continue
		}
		respHeaders[k] = append([]string(nil), values...)
	}
	return respHeaders
}
