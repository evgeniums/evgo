package bare_bones_server

import (
	"github.com/evgeniums/evgo/pkg/api/api_server"
	"github.com/evgeniums/evgo/pkg/api/api_server/rest_api_gin_server"
	"github.com/evgeniums/evgo/pkg/api/noauth_server"
	"github.com/evgeniums/evgo/pkg/app_context"
	"github.com/evgeniums/evgo/pkg/auth"
	"github.com/evgeniums/evgo/pkg/auth/auth_methods/auth_factory"
	"github.com/evgeniums/evgo/pkg/auth/auth_methods/auth_token"
	"github.com/evgeniums/evgo/pkg/auth/auth_service"
	"github.com/evgeniums/evgo/pkg/auth/auth_session"
	"github.com/evgeniums/evgo/pkg/config/object_config"
	"github.com/evgeniums/evgo/pkg/multitenancy"
	"github.com/evgeniums/evgo/pkg/signature"
	"github.com/evgeniums/evgo/pkg/sms"
	"github.com/evgeniums/evgo/pkg/utils"
)

type Server interface {
	ApiServer() api_server.Server
	Auth() auth.Auth
	SmsManager() sms.SmsManager
	SignatureManager() signature.SignatureManager
	AuthService() *auth_service.AuthService
}

type ApiSeverBuilder = func() api_server.Server

type Config struct {
	Auth             auth.Auth
	Server           api_server.Server
	SmsManager       sms.SmsManager
	SmsProviders     sms.ProviderFactory
	SignatureManager signature.SignatureManager

	StatelessTokens *auth_token.StatelessOptions

	ServerBuilder    ApiSeverBuilder
	ServerConfigPath string

	WithoutStatusService bool
	WithoutAuthService   bool
	WithoutDynamicTables bool

	// Add public, unauthenticated health endpoints (see api_server.HealthService).
	WithHealthService bool

	MultitenancyBaseServices bool

	DefaultPoolServiceName   string
	DefaultPoolServiceType   string
	DefaultPublicPoolService bool
}

type pimpl struct {
	auth             auth.Auth
	server           api_server.Server
	smsManager       sms.SmsManager
	smsProviders     sms.ProviderFactory
	users            auth_session.WithUserSessionManager
	signatureManager signature.SignatureManager
	statelessTokens  *auth_token.StatelessOptions
	serverBuilder    ApiSeverBuilder
	serverConfigPath string
	authService      *auth_service.AuthService
}

type BareBonesServerBaseConfig struct {
	noauth_server.PoolServiceConfig
}

type BareBonesServerBase struct {
	pimpl

	config BareBonesServerBaseConfig

	WithoutStatusService bool
	WithoutAuthService   bool
	WithoutDynamicTables bool
	WithHealthService    bool

	MultitenancyBaseServices bool
}

func (s *BareBonesServerBase) Config() interface{} {
	return &s.config
}

func (s *BareBonesServerBase) Construct(users auth_session.WithUserSessionManager, config ...Config) {
	s.pimpl.users = users
	if len(config) != 0 {
		cfg := config[0]
		s.pimpl.server = cfg.Server
		s.pimpl.auth = cfg.Auth
		s.pimpl.smsManager = cfg.SmsManager
		s.pimpl.smsProviders = cfg.SmsProviders
		s.pimpl.signatureManager = cfg.SignatureManager
		s.pimpl.statelessTokens = cfg.StatelessTokens
		s.pimpl.serverBuilder = cfg.ServerBuilder
		s.pimpl.serverConfigPath = cfg.ServerConfigPath

		s.WithoutDynamicTables = cfg.WithoutDynamicTables
		s.WithoutStatusService = cfg.WithoutStatusService
		s.WithoutAuthService = cfg.WithoutAuthService
		s.WithHealthService = cfg.WithHealthService
		s.MultitenancyBaseServices = cfg.MultitenancyBaseServices

		s.config.POOL_SERVICE_NAME = cfg.DefaultPoolServiceName
		s.config.POOL_SERVICE_TYPE = cfg.DefaultPoolServiceType
		s.config.PUBLIC_POOL_SERVICE = cfg.DefaultPublicPoolService
	}
}

func New(users auth_session.WithUserSessionManager, config ...Config) *BareBonesServerBase {
	s := &BareBonesServerBase{}
	s.Construct(users, config...)
	return s
}

func (s *BareBonesServerBase) Init(app app_context.Context, tenancyManager multitenancy.Multitenancy, configPath ...string) error {

	path := utils.OptionalArg("server", configPath...)

	// load configuration
	err := object_config.LoadLogValidate(app.Cfg(), app.Logger(), app.Validator(), s, path)
	if err != nil {
		return app.Logger().PushFatalStack("failed to load bare bone server configuration", err)
	}

	// init SMS manager
	if s.pimpl.smsManager == nil && s.pimpl.smsProviders != nil {
		smsManager := sms.NewSmsManager()
		err := smsManager.Init(app.Cfg(), app.Logger(), app.Validator(), s.pimpl.smsProviders, "sms")
		if err != nil {
			return app.Logger().PushFatalStack("failed to init SMS manager", err)
		}
		s.pimpl.smsManager = smsManager
	}

	// init auth controller
	if s.pimpl.auth == nil {
		auth := auth.NewAuth()
		authPath := object_config.Key(path, "auth")
		err = auth.Init(app.Cfg(), app.Logger(), app.Validator(), &auth_factory.DefaultAuthFactory{Users: s.pimpl.users, SmsManager: s.pimpl.smsManager, SignatureManager: s.pimpl.signatureManager, Stateless: s.pimpl.statelessTokens}, authPath)
		if err != nil {
			return app.Logger().PushFatalStack("failed to init auth manager", err)
		}
		s.pimpl.auth = auth
	}

	// init REST API server
	if s.pimpl.server == nil {

		configPath := s.pimpl.serverConfigPath
		if s.pimpl.serverBuilder != nil {
			s.pimpl.server = s.pimpl.serverBuilder()
		} else {
			s.pimpl.server = rest_api_gin_server.NewServer()
			configPath = "rest_api_server"
		}

		err = s.initFromPoolService(app, s.pimpl.server)
		if err != nil {
			return err
		}

		serverPath := object_config.Key(path, configPath)
		err = s.pimpl.server.Init(app, s.pimpl.auth, tenancyManager, serverPath)
		if err != nil {
			return app.Logger().PushFatalStack("failed to init API server", err)
		}
	}

	// add services
	if !s.WithoutStatusService {
		api_server.AddServiceToServer(s.pimpl.server, api_server.NewStatusService(s.MultitenancyBaseServices))
	}
	if !s.WithoutDynamicTables {
		api_server.AddServiceToServer(s.pimpl.server, api_server.NewDynamicTablesService(s.MultitenancyBaseServices))
	}
	if !s.WithoutAuthService {
		s.pimpl.authService = auth_service.NewAuthService(s.MultitenancyBaseServices)
		api_server.AddServiceToServer(s.pimpl.server, s.pimpl.authService)
	}

	if s.WithHealthService {
		err = api_server.AddHealthService(s.pimpl.server, app.Db())
		if err != nil {
			return app.Logger().PushFatalStack("failed to add health service", err)
		}
	}

	if s.pimpl.smsManager != nil {
		s.pimpl.smsManager.AttachToErrorManager(s.pimpl.server)
	}

	// done
	return nil
}

func (s *BareBonesServerBase) initFromPoolService(app app_context.Context, apiServer api_server.Server) error {
	_, err := noauth_server.InitFromPoolService(app, apiServer, &s.config)
	return err
}

func (s *BareBonesServerBase) Auth() auth.Auth {
	return s.pimpl.auth
}

func (s *BareBonesServerBase) ApiServer() api_server.Server {
	return s.pimpl.server
}

func (s *BareBonesServerBase) SmsManager() sms.SmsManager {
	return s.pimpl.smsManager
}

func (s *BareBonesServerBase) SignatureManager() signature.SignatureManager {
	return s.pimpl.signatureManager
}

func (s *BareBonesServerBase) AuthService() *auth_service.AuthService {
	return s.pimpl.authService
}
