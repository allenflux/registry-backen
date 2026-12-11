package config

import (
	"errors"
	"math"
	"net/url"
	"strconv"
)

type Config struct {
	ProjectID                            string
	DripEnv                              string
	SlackRegistryChannelWebhook          string
	JWTSecret                            string
	DiscordSecurityChannelWebhook        string
	DiscordSecurityPrivateChannelWebhook string
	SecretScannerURL                     string
	IDTokenAudience                      string
	AlgoliaAppID                         string
	AlgoliaAPIKey                        string
	CloudStorageBucketName               string
	NodePackBaseURL                      *url.URL
	NodePackStorageDir                   string
	NodePackMirrorDir                    string
	NodePackCacheMaxBytes                int64
	AWSNodePackBucket                    string
	RegistryAdminKey                     string
	RegistryAdminPassword                string
	RegistryNodeVerifierKey              string
	MixpanelToken                        string
	PubSubTopic                          string
	NewRelicLicenseKey                   string
}

const DefaultNodePackCacheMaxBytes int64 = 10 << 30

func ParseNodePackCacheMaxGiB(raw string) (int64, error) {
	if raw == "" {
		return DefaultNodePackCacheMaxBytes, nil
	}
	const gib int64 = 1 << 30
	size, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || size <= 0 || size > math.MaxInt64/gib {
		return 0, errors.New("NODE_PACK_CACHE_MAX_GIB must be a positive integer in GiB")
	}
	return size * gib, nil
}

// ParseNodePackBaseURL accepts a public URL rooted at the node storage bucket.
func ParseNodePackBaseURL(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("NODE_PACK_BASE_URL must be an absolute HTTP(S) URL without credentials, query or fragment")
	}
	return u, nil
}
