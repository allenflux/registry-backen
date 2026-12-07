package implementation

import (
	"registry-backend/config"
	"registry-backend/ent"
	"registry-backend/gateways/algolia"
	"registry-backend/gateways/discord"
	"registry-backend/gateways/pubsub"
	gateway "registry-backend/gateways/slack"
	"registry-backend/gateways/storage"
	dripservices_comfyci "registry-backend/services/comfy_ci"
	dripservices "registry-backend/services/registry"

	"github.com/mixpanel/mixpanel-go"
	"github.com/newrelic/go-agent/v3/newrelic"
)

type DripStrictServerImplementation struct {
	Client          *ent.Client
	config          *config.Config
	ComfyCIService  *dripservices_comfyci.ComfyCIService
	RegistryService *dripservices.RegistryService
	MixpanelService *mixpanel.ApiClient
	NewRelicApp     *newrelic.Application
}

func NewStrictServerImplementation(
	client *ent.Client,
	config *config.Config,
	storageService storage.StorageService,
	pubsubService pubsub.PubSubService,
	slackService gateway.SlackService,
	discordService discord.DiscordService,
	algolia algolia.AlgoliaService,
	newRelicApp *newrelic.Application) *DripStrictServerImplementation {
	var analytics *mixpanel.ApiClient
	if config != nil && config.MixpanelToken != "" {
		analytics = mixpanel.NewApiClient(config.MixpanelToken)
	}
	return &DripStrictServerImplementation{
		Client:          client,
		config:          config,
		ComfyCIService:  dripservices_comfyci.NewComfyCIService(config),
		RegistryService: dripservices.NewRegistryService(storageService, pubsubService, slackService, discordService, algolia, config, newRelicApp),
		MixpanelService: analytics,
		NewRelicApp:     newRelicApp,
	}
}
