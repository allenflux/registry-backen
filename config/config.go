package config

import (
	"errors"
	"net/url"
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
	AWSNodePackBucket                    string
	RegistryAdminKey                     string
	RegistryAdminPassword                string
	MixpanelToken                        string
	PubSubTopic                          string
	NewRelicLicenseKey                   string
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
