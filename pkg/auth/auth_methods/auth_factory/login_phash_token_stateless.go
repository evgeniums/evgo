package auth_factory

import (
	"strings"

	"github.com/evgeniums/evgo/pkg/auth"
	"github.com/evgeniums/evgo/pkg/auth/auth_methods/auth_login_phash"
	"github.com/evgeniums/evgo/pkg/auth/auth_methods/auth_token"
	"github.com/evgeniums/evgo/pkg/auth/auth_session"
	"github.com/evgeniums/evgo/pkg/config"
	"github.com/evgeniums/evgo/pkg/config/object_config"
	"github.com/evgeniums/evgo/pkg/logger"
	"github.com/evgeniums/evgo/pkg/utils"
	"github.com/evgeniums/evgo/pkg/validator"
)

// LoginphashStatelessToken is LoginphashToken without sessions. It has the same protocol name and reads the
// same configuration sections.
type LoginphashStatelessToken struct {
	auth.AuthSchema

	Login *auth_login_phash.LoginHandler
	Token *auth_token.StatelessNewTokenHandler
}

// EnableScram makes a login handler offer sign-in v2, with the secrets of the tokens for its negotiate tokens. They
// also give the key of the salts of unknown logins, unless one is configured. The token handler need not be
// initialized yet.
func EnableScram(login *auth_login_phash.LoginHandler, token *auth_token.StatelessTokenHandler) {
	login.EnableScram(func() auth.AuthParameterEncryption {
		return token.DerivedCipher(auth_login_phash.NegotiatePurpose)
	})
	login.SetFakeSaltSource(func() []byte {
		return token.DerivedKey(auth_login_phash.FakeSaltPurpose)
	})
}

func NewLoginphashStatelessToken(users auth_session.WithAuthUserManager, options auth_token.StatelessOptions) *LoginphashStatelessToken {
	l := &LoginphashStatelessToken{}
	l.Construct()
	l.Login = auth_login_phash.New(users)
	l.Token = auth_token.NewStatelessNewToken(users, options)
	return l
}

func (l *LoginphashStatelessToken) Init(cfg config.Config, log logger.Logger, vld validator.Validator, configPath ...string) error {

	l.AuthHandlerBase.Init(LoginPhashTokenProtocol)
	l.SetName(LoginPhashTokenProtocol)
	l.AuthSchema.SetAggregation(auth.And)

	path := utils.OptionalArg("auth_manager.methods", configPath...)
	pathParts := strings.Split(path, ".")
	parentPath := strings.Join(pathParts[:len(pathParts)-1], ".")

	err := l.Login.Init(cfg, log, vld, object_config.Key(parentPath, auth_login_phash.LoginProtocol))
	if err != nil {
		return log.PushFatalStack("failed to init login handler", err)
	}

	err = l.Token.Init(cfg, log, vld, object_config.Key(parentPath, auth_token.TokenProtocol))
	if err != nil {
		return log.PushFatalStack("failed to init token handler", err)
	}

	EnableScram(l.Login, &l.Token.StatelessTokenHandler)

	l.AuthSchema.AppendHandlers(l.Login, l.Token)
	return nil
}

func (l *LoginphashStatelessToken) Handlers() []auth.AuthHandler {
	return l.AuthSchema.Handlers()
}

func (l *LoginphashStatelessToken) SetAuthManager(manager auth.AuthManager) {
	manager.Schemas().AddHandler(l)
}
