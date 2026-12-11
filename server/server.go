package server

import (
	"context"
	"fmt"
	"net/http"
	"registry-backend/config"
	generated "registry-backend/drip"
	"registry-backend/ent"
	"registry-backend/gateways/algolia"
	"registry-backend/gateways/discord"
	"registry-backend/gateways/pubsub"
	"registry-backend/gateways/slack"
	"registry-backend/gateways/storage"
	handler "registry-backend/server/handlers"
	"registry-backend/server/implementation"
	"registry-backend/server/middleware"
	"registry-backend/server/middleware/authentication"
	drip_authorization "registry-backend/server/middleware/authorization"
	"strings"
	"time"

	monitoring "cloud.google.com/go/monitoring/apiv3/v2"
	"github.com/labstack/echo/v4"
	labstack_middleware "github.com/labstack/echo/v4/middleware"
	"github.com/newrelic/go-agent/v3/integrations/nrecho-v4"
	"github.com/newrelic/go-agent/v3/newrelic"
	"github.com/rs/zerolog/log"
)

type ServerDependencies struct {
	StorageService   storage.StorageService
	PubSubService    pubsub.PubSubService
	SlackService     slack.SlackService
	AlgoliaService   algolia.AlgoliaService
	DiscordService   discord.DiscordService
	MonitoringClient monitoring.MetricClient
}

type Server struct {
	Client       *ent.Client
	Config       *config.Config
	Dependencies *ServerDependencies
	NewRelicApp  *newrelic.Application
}

func NewServer(client *ent.Client, config *config.Config) (*Server, error) {
	deps, err := initializeDependencies(config)
	if err != nil {
		return nil, err
	}

	app, err := newrelic.NewApplication(
		newrelic.ConfigAppName(fmt.Sprintf("registry-%s", config.DripEnv)),
		newrelic.ConfigLicense(config.NewRelicLicenseKey),
		newrelic.ConfigAppLogForwardingEnabled(true),
		newrelic.ConfigDebugLogger(log.Logger),
		newrelic.ConfigDistributedTracerEnabled(true),
		newrelic.ConfigEnabled(config.DripEnv != "selfhosted" || config.NewRelicLicenseKey != ""),
	)
	if err != nil {
		log.Error().Err(err).Msg("Failed to initialize NewRelic application")
	}

	return &Server{
		Client:       client,
		Config:       config,
		Dependencies: deps,
		NewRelicApp:  app,
	}, nil
}

func initializeDependencies(config *config.Config) (*ServerDependencies, error) {
	storageService, err := storage.NewStorageService(config)
	if err != nil {
		log.Error().Err(err).Msg("Failed to initialize storage service")
		return nil, err
	}

	pubsubService, err := pubsub.NewPubSubService(config)
	if err != nil {
		log.Error().Err(err).Msg("Failed to initialize pub/sub service")
		return nil, err
	}

	slackService := slack.NewSlackService(config)

	algoliaService, err := algolia.NewAlgoliaService(config)
	if err != nil {
		log.Error().Err(err).Msg("Failed to initialize Algolia service")
		return nil, err
	}

	discordService := discord.NewDiscordService(config)

	dependencies := &ServerDependencies{
		StorageService: storageService,
		SlackService:   slackService,
		PubSubService:  pubsubService,
		AlgoliaService: algoliaService,
		DiscordService: discordService,
	}
	if config.DripEnv != "selfhosted" && config.NodePackStorageDir == "" {
		mon, err := monitoring.NewMetricClient(context.Background())
		if err != nil {
			log.Error().Err(err).Msg("Failed to initialize monitoring client")
			return nil, err
		}
		dependencies.MonitoringClient = *mon
	}
	return dependencies, nil
}

func (s *Server) Start() error {
	e := echo.New()
	e.HideBanner = true

	// Apply middleware
	e.Use(nrecho.Middleware(s.NewRelicApp))
	e.Use(middleware.TracingMiddleware)
	e.Use(labstack_middleware.CORSWithConfig(labstack_middleware.CORSConfig{
		AllowOrigins: []string{"*"},
		AllowMethods: []string{"*"},
		AllowHeaders: []string{"*"},
		AllowOriginFunc: func(origin string) (bool, error) {
			return true, nil
		},
		AllowCredentials: true,
	}))
	if s.Config.DripEnv != "selfhosted" && s.Config.NodePackStorageDir == "" {
		e.Use(middleware.RequestLoggerMiddleware())
		e.Use(middleware.ResponseLoggerMiddleware())
	}
	//e.Use(metric.MetricsMiddleware(&s.Dependencies.MonitoringClient, s.Config))
	e.Use(authentication.FirebaseAuthMiddleware(s.Client))
	e.Use(authentication.ServiceAccountAuthMiddleware())
	e.Use(authentication.JWTAdminAuthMiddleware(s.Client, s.Config.JWTSecret))

	// Attach implementation of the generated OAPI strict server
	impl := implementation.NewStrictServerImplementation(
		s.Client, s.Config, s.Dependencies.StorageService, s.Dependencies.PubSubService,
		s.Dependencies.SlackService,
		s.Dependencies.DiscordService, s.Dependencies.AlgoliaService, s.NewRelicApp)

	// Define middleware for authorization
	authorizationManager := drip_authorization.NewAuthorizationManager(s.Client, impl.RegistryService, s.NewRelicApp)
	middlewares := []generated.StrictMiddlewareFunc{
		authorizationManager.AuthorizationMiddleware(),
	}

	// Create the strict handler with middlewares
	wrapped := generated.NewStrictHandler(impl, middlewares)

	// Register routes
	generated.RegisterHandlers(e, wrapped)

	if s.Config.DripEnv == "selfhosted" {
		admin, err := handler.NewSelfhostedAdminHandler(s.Config.RegistryAdminKey, s.Config.RegistryAdminPassword, s.Config.RegistryNodeVerifierKey, s.Config.NodePackBaseURL, impl)
		if err != nil {
			return err
		}
		e.Pre(routeSelfhostedAdmin(admin))
	}

	// Define public routes
	e.GET("/openapi", handler.SwaggerHandler)
	e.GET("/health", s.HealthCheckHandler)

	artifacts := storage.LocalArtifactHandler(s.Dependencies.StorageService, func(ctx context.Context, object string) error {
		err := impl.RegistryService.CompleteLocalNodeUpload(ctx, s.Client, object)
		if err != nil {
			log.Error().Err(err).Str("artifact", object).Msg("Failed to publish validated node ZIP")
		}
		return err
	}, func(ctx context.Context, object string, deletedAt time.Time) error {
		err := impl.RegistryService.CompleteLocalNodeRestore(ctx, s.Client, object, deletedAt)
		if err != nil {
			log.Error().Err(err).Str("artifact", object).Msg("Failed to restore validated node ZIP")
		}
		return err
	}, func(ctx context.Context, object string, deletedAt time.Time) error {
		return impl.RegistryService.AllowNewLocalRestoreZIP(ctx, s.Client, object, deletedAt)
	})
	if artifacts != nil {
		e.Pre(func(next echo.HandlerFunc) echo.HandlerFunc {
			return func(c echo.Context) error {
				if strings.HasPrefix(c.Request().URL.Path, storage.LocalArtifactPath+"/") {
					artifacts.ServeHTTP(c.Response(), c.Request())
					return nil
				}
				return next(c)
			}
		})
	}

	// Start the server
	return e.Start(":8080")
}

func routeSelfhostedAdmin(admin http.Handler) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			if strings.HasPrefix(c.Request().URL.Path, handler.SelfhostedAdminPath+"/") {
				admin.ServeHTTP(c.Response(), c.Request())
				return nil
			}
			return next(c)
		}
	}
}

// HealthCheckHandler performs health checks on the critical dependencies
func (s *Server) HealthCheckHandler(c echo.Context) error {
	// This could be extended to check storage, slack, and other dependencies
	return c.String(200, "OK")
}
