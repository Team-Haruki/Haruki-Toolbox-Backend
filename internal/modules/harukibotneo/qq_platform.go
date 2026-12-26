package harukibotneo

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

const (
	qqPlatformURL     = "https://api.bot.qq.com"
	qqPlatformTimeout = 10 * time.Second
	maxPlatformAnswer = 64 << 10
	maxAppNameBytes   = 128 // of the column
)

var (
	errAppCredentials      = errors.New("the AppID and the AppSecret do not belong together")
	errPlatformUnavailable = errors.New("the QQ platform cannot be asked at the moment")
)

// platformRefusal is an answer of the platform that says nothing about the
// credentials, such as one about the network the request comes from.
type platformRefusal struct{ code int }

func (r platformRefusal) Error() string {
	return fmt.Sprintf("the QQ platform refuses with code %d", r.code)
}

// qqPlatform asks Tencent whether somebody runs an official bot. The secret of
// an app is as good as a password, and the token that it buys is the one that
// the running bot uses. Neither may leave this file, not even in an error.
type qqPlatform struct {
	url    string
	client *http.Client
}

func newQQPlatform() *qqPlatform {
	// No proxy: owners may have to allow the address that this server shows.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &qqPlatform{url: qqPlatformURL, client: &http.Client{
		Transport:     transport,
		Timeout:       qqPlatformTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// CheckApp returns the name of the bot if secret is that of the app. The name is
// empty when only the name could not be read. Asking for a token again gives the
// same one, so this does not disturb a running bot.
func (p *qqPlatform) CheckApp(ctx context.Context, appID, secret string) (name string, err error) {
	body, err := json.Marshal(map[string]string{"appId": appID, "clientSecret": secret})
	if err != nil {
		return "", errAppCredentials
	}
	var token struct {
		Code        int    `json:"code"`
		AccessToken string `json:"access_token"`
	}
	// It answers 200 to a refused request as well; the code tells.
	if status, err := p.ask(ctx, http.MethodPost, "/app/getAppAccessToken", "", body, &token); err != nil || status != http.StatusOK {
		harukiLogger.Warnf("Bot apps: the QQ platform gave no usable answer for a token: status %d, %v", status, err)
		return "", errPlatformUnavailable
	}
	switch {
	case token.Code == 100007, token.Code == 100016, token.Code == 10004:
		return "", errAppCredentials
	case token.Code == 100001: // too many requests
		return "", errPlatformUnavailable
	case token.Code != 0:
		return "", platformRefusal{token.Code}
	case token.AccessToken == "":
		return "", errPlatformUnavailable
	}

	var me struct {
		ErrCode  int    `json:"err_code"`
		Username string `json:"username"`
	}
	status, err := p.ask(ctx, http.MethodGet, "/users/@me", "QQBot "+token.AccessToken, nil, &me)
	if err != nil || status != http.StatusOK || me.ErrCode != 0 {
		harukiLogger.Infof("Bot apps: the name of an app could not be read: status %d, code %d, %v", status, me.ErrCode, err)
		return "", nil
	}
	return cleanAppName(me.Username), nil
}

func (p *qqPlatform) ask(ctx context.Context, method, path, authorization string, body []byte, answer any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, p.url+path, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxPlatformAnswer))
	if err != nil {
		return resp.StatusCode, err
	}
	if json.Unmarshal(raw, answer) != nil {
		// What it could not read may be the token.
		return resp.StatusCode, errors.New("the answer is not the JSON that was expected")
	}
	return resp.StatusCode, nil
}

// cleanAppName makes a name fit to be shown and stored.
func cleanAppName(name string) string {
	name = strings.Map(func(r rune) rune {
		if r == unicode.ReplacementChar || !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	end := len(name)
	for end > maxAppNameBytes {
		_, size := utf8.DecodeLastRuneInString(name[:end])
		end -= size
	}
	return name[:end]
}
