package feishu

import (
	"strings"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
)

const (
	defaultLarkRequestTimeout            = 2 * time.Minute
	sendIMFileTimeout                    = 2 * time.Minute
	inboundMessageParseTimeout           = 30 * time.Second
	asyncInboundFailureNoticeTimeout     = 10 * time.Second
	previewDriveSummaryTimeout           = 20 * time.Second
	previewDriveCleanupTimeout           = 45 * time.Second
	previewDriveBackgroundCleanupTimeout = 45 * time.Second
)

func NewLarkClient(appID, appSecret string, options ...lark.ClientOptionFunc) *lark.Client {
	// The SDK managers are process globals. Installing a cache on every client
	// construction replaces managers while other clients are using them.
	larkTokenCacheOnce.Do(func() {
		larkcore.NewCache(&larkcore.Config{TokenCache: sharedLarkTokenCache})
	})
	clientOptions := []lark.ClientOptionFunc{
		lark.WithReqTimeout(defaultLarkRequestTimeout),
	}
	clientOptions = append(clientOptions, options...)
	clientOptions = append(clientOptions, func(config *larkcore.Config) {
		// Even WithTokenCache(sharedLarkTokenCache) would rewrite SDK globals.
		config.TokenCache = nil
		sharedLarkTokenCache.registerIssuer(config.AppId, config.BaseUrl)
		larkcore.NewHttpClient(config) // preserve the SDK's effective client and timeout.
		config.HttpClient = &larkTokenHTTPClient{
			base: config.HttpClient, appID: config.AppId, cache: sharedLarkTokenCache,
			auth: sharedLarkAuthFlights, timeout: config.ReqTimeout,
		}
	})
	return lark.NewClient(
		strings.TrimSpace(appID),
		strings.TrimSpace(appSecret),
		clientOptions...,
	)
}

func NewLarkClientWithOpenBaseURL(appID, appSecret, openBaseURL string) *lark.Client {
	var options []lark.ClientOptionFunc
	if openBaseURL = strings.TrimSpace(openBaseURL); openBaseURL != "" {
		options = append(options, lark.WithOpenBaseUrl(openBaseURL))
	}
	return NewLarkClient(appID, appSecret, options...)
}
