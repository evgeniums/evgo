package auth_token

import (
	"context"
	"encoding/hex"
	"errors"
	"time"

	"github.com/evgeniums/evgo/pkg/auth"
	"github.com/evgeniums/evgo/pkg/auth/auth_session"
	"github.com/evgeniums/evgo/pkg/common"
	"github.com/evgeniums/evgo/pkg/config"
	"github.com/evgeniums/evgo/pkg/config/object_config"
	"github.com/evgeniums/evgo/pkg/crypt_utils"
	"github.com/evgeniums/evgo/pkg/generic_error"
	"github.com/evgeniums/evgo/pkg/logger"
	"github.com/evgeniums/evgo/pkg/op_context"
	"github.com/evgeniums/evgo/pkg/utils"
	"github.com/evgeniums/evgo/pkg/validator"
)

// The stateless token method keeps no sessions. The token itself names the login and the sign-in it was
// issued by (the session id of the request), and every request loads the user, so that a blocked one is
// refused at once. There are no refresh tokens and a token is never prolonged: when it expires the client
// signs in again.
//
// A sign-out is remembered in the cache until the tokens of that sign-in expire. With the in-memory cache it
// is per process and is lost at restart.

// RecommendedSecretLength is the length of a random secret below which a warning is logged.
const RecommendedSecretLength = 32

const statelessPurpose = "evgo-token/stateless"
const signedOutCacheKey = "signed-out/"

// AuthenticatedHook is called for every authenticated request and at sign-in, where signIn is true.
type AuthenticatedHook interface {
	OnAuthenticated(sctx context.Context, signIn bool) error
}

// TokenRevocation refuses tokens that are not expired yet, for example all those issued before a time.
type TokenRevocation interface {
	TokenValid(sctx context.Context, user auth.User, signInId string, issuedAt time.Time) (bool, error)
}

// StatelessOptions are optional.
type StatelessOptions struct {
	Hook       AuthenticatedHook
	Revocation TokenRevocation
}

type StatelessTokenHandlerConfig struct {
	ACCESS_TOKEN_TTL_SECONDS int    `default:"900" validate:"gt=0"`
	REFRESH_PATH             string `default:"/auth/refresh"`
	LOGOUT_PATH              string `default:"/auth/logout"`

	AUTH_BEARER_HEADER bool `default:"false"`

	ACCESS_TOKEN_NAME string `default:"access"`
	DIRECT_TOKEN_NAME bool
}

type StatelessTokenHandler struct {
	auth.AuthHandlerBase
	StatelessTokenHandlerConfig

	users      auth_session.WithAuthUserManager
	options    StatelessOptions
	encryption *auth.AuthParameterEncryptionBase

	baseProtocolName string
}

func NewStateless(users auth_session.WithAuthUserManager, options ...StatelessOptions) *StatelessTokenHandler {
	a := &StatelessTokenHandler{users: users}
	a.options = utils.OptionalArg(StatelessOptions{}, options...)
	return a
}

func (a *StatelessTokenHandler) Config() interface{} {
	return &a.StatelessTokenHandlerConfig
}

func (a *StatelessTokenHandler) Init(cfg config.Config, log logger.Logger, vld validator.Validator, configPath ...string) error {

	a.AuthHandlerBase.Init(TokenProtocol)
	a.baseProtocolName = TokenProtocol

	path := utils.OptionalArg("auth.methods.token", configPath...)

	err := object_config.LoadLogValidate(cfg, log, vld, a, path)
	if err != nil {
		return log.PushFatalStack("failed to load configuration of TOKEN handler", err)
	}

	encryption := &auth.AuthParameterEncryptionBase{}
	err = encryption.Init(cfg, log, vld, path)
	if err != nil {
		return log.PushFatalStack("failed to load configuration of auth token encryption", err)
	}
	encryption.UseHkdf()
	encryption.SetPurpose(statelessPurpose)
	if encryption.SecretLength() < RecommendedSecretLength {
		log.Warn("the secret of auth tokens is too short, use a random value of at least 32 characters",
			logger.Fields{"config_path": path})
	}
	a.encryption = encryption

	return nil
}

func (a *StatelessTokenHandler) ErrorDescriptions() map[string]string {
	return ErrorDescriptions
}

func (a *StatelessTokenHandler) ErrorProtocolCodes() map[string]int {
	return ErrorProtocolCodes
}

func (a *StatelessTokenHandler) SetAuthManager(manager auth.AuthManager) {
	manager.Schemas().AddHandler(a)
}

// Cipher is for minting tokens out of band with GenStatelessToken.
func (a *StatelessTokenHandler) Cipher() auth.AuthParameterEncryption {
	return a.encryption
}

// DerivedCipher encrypts with the secrets of the tokens for another purpose: what it makes is not accepted as a token.
func (a *StatelessTokenHandler) DerivedCipher(purpose string) auth.AuthParameterEncryption {
	derived := *a.encryption
	derived.SetPurpose(purpose)
	return &derived
}

// DerivedKey is a key for another use, derived from the current secret of the tokens.
func (a *StatelessTokenHandler) DerivedKey(purpose string) []byte {
	return a.encryption.DeriveKey(purpose)
}

func (a *StatelessTokenHandler) Handle(sctx context.Context) (bool, error) {

	// setup
	ctx := op_context.OpContext[auth.AuthContext](sctx)
	c := ctx.TraceInMethod("StatelessTokenHandler.Handle")
	var err error
	onExit := func() {
		if err != nil {
			c.SetError(err)
		}
		ctx.TraceOutMethod()
	}
	defer onExit()

	refuse := func(code string, reason string) (bool, error) {
		err = errors.New(reason)
		ctx.SetGenericErrorCode(code)
		return true, err
	}

	path := ctx.GetRequestPath()
	if path == a.REFRESH_PATH {
		return refuse(ErrorCodeRefreshDisabled, "refresh disabled")
	}

	// decode the token
	var exists bool
	token := &Token{}
	if a.AUTH_BEARER_HEADER {
		exists, err = auth.GetAndDecodeBearer(sctx, a.encryption, token)
	} else {
		exists, err = a.encryption.GetAuthParameter(sctx, a.baseProtocolName, a.ACCESS_TOKEN_NAME, token,
			ctx.GetAuthParameter(a.baseProtocolName, TagName), a.DIRECT_TOKEN_NAME)
	}
	if err != nil {
		// also a token of a retired secret or of the session based method: the client just signs in again
		c.SetMessage("failed to decrypt token")
		ctx.SetGenericErrorCode(ErrorCodeTokenExpired)
		return true, err
	}
	if !exists {
		return true, errors.New("token missing")
	}

	c.LoggerFields()["token"] = token.Id
	ctx.SetLoggerField("user", token.UserDisplay)
	ctx.SetLoggerField("session", token.SessionId)

	if token.UserLogin == "" || token.SessionId == "" {
		return refuse(ErrorCodeTokenExpired, "token without login or sign-in")
	}
	if token.Expired() {
		return refuse(ErrorCodeTokenExpired, "token expired")
	}
	if token.Type != a.ACCESS_TOKEN_NAME {
		return refuse(ErrorCodeInvalidToken, "token types mismatch")
	}
	if ctx.GetTenancy() != nil || token.Tenancy != "" {
		if ctx.GetTenancy() == nil || token.Tenancy != ctx.GetTenancy().GetID() {
			c.LoggerFields()["token_tenancy"] = token.Tenancy
			return refuse(ErrorCodeSessionExpired, "invalid tenancy")
		}
	}

	signedOut, err := ctx.Cache().Get(signedOutCacheKey+token.SessionId, &signedOutItem{})
	if err != nil {
		c.SetMessage("failed to check signed out tokens")
		ctx.SetGenericErrorCode(generic_error.ErrorCodeInternalServerError)
		return true, err
	}
	if signedOut {
		return refuse(ErrorCodeSessionExpired, "signed out")
	}

	// find user, the finder may set its own error code
	user, err := a.users.AuthUserManager().FindAuthUser(sctx, token.UserLogin, token.Parameters)
	if err != nil {
		c.SetMessage("failed to load user")
		ctx.SetGenericErrorCode(generic_error.ErrorCodeInternalServerError)
		return true, err
	}
	if user == nil {
		return refuse(ErrorCodeUnknownUser, "user not found")
	}
	ctx.SetLoggerField("user", user.Display())
	if user.IsBlocked() {
		return refuse(ErrorCodeSessionExpired, "login blocked")
	}

	if a.options.Revocation != nil {
		valid, err1 := a.options.Revocation.TokenValid(sctx, user, token.SessionId, time.Unix(token.IssuedAt, 0))
		if err1 != nil {
			c.SetMessage("failed to check revocation of token")
			ctx.SetGenericErrorCode(generic_error.ErrorCodeInternalServerError)
			err = err1
			return true, err
		}
		if !valid {
			return refuse(ErrorCodeSessionExpired, "token revoked")
		}
	}

	ctx.SetAuthUser(user)
	err = a.users.AuthUserManager().FillAuthUser(sctx, true)
	if err != nil {
		c.SetMessage("failed to fill auth user")
		return true, err
	}

	ctx.SetSessionId(token.SessionId)
	ctx.LoadSessionParameters(token.Parameters)

	if a.options.Hook != nil {
		err = a.options.Hook.OnAuthenticated(sctx, false)
		if err != nil {
			c.SetMessage("failed in authentication hook")
			ctx.SetGenericErrorCode(generic_error.ErrorCodeInternalServerError)
			return true, err
		}
	}

	if path == a.LOGOUT_PATH {
		ctx.SetAuthUser(nil)
		// no token of this sign-in lives longer than a TTL from now
		item := &signedOutItem{}
		item.InitCreatedAt()
		err = ctx.Cache().Set(signedOutCacheKey+token.SessionId, item, a.ACCESS_TOKEN_TTL_SECONDS)
		if err != nil {
			c.SetMessage("failed to remember sign-out")
			ctx.SetGenericErrorCode(generic_error.ErrorCodeInternalServerError)
			return true, err
		}
	}

	ctx.SetAuthTimer(time.NewTimer(time.Until(token.Exp)))

	return true, nil
}

type signedOutItem struct {
	common.CreatedAtBase
}

// StatelessNewTokenHandler issues the token after another handler of the schema authenticated the user.
type StatelessNewTokenHandler struct {
	StatelessTokenHandler
}

func NewStatelessNewToken(users auth_session.WithAuthUserManager, options ...StatelessOptions) *StatelessNewTokenHandler {
	a := &StatelessNewTokenHandler{}
	a.users = users
	a.options = utils.OptionalArg(StatelessOptions{}, options...)
	return a
}

func (a *StatelessNewTokenHandler) Init(cfg config.Config, log logger.Logger, vld validator.Validator, configPath ...string) error {

	err := a.StatelessTokenHandler.Init(cfg, log, vld, configPath...)
	if err != nil {
		return err
	}

	a.AuthHandlerBase.Init(NewTokenProtocol)

	return nil
}

func (a *StatelessNewTokenHandler) Handle(sctx context.Context) (bool, error) {

	// setup
	ctx := op_context.OpContext[auth.AuthContext](sctx)
	c := ctx.TraceInMethod("StatelessNewTokenHandler.Handle")
	var err error
	onExit := func() {
		if err != nil {
			c.SetError(err)
		}
		ctx.TraceOutMethod()
	}
	defer onExit()

	// check if user was already authenticated
	if ctx.AuthUser() == nil {
		return false, nil
	}

	fail := func(message string) (bool, error) {
		c.SetMessage(message)
		ctx.SetGenericErrorCode(generic_error.ErrorCodeInternalServerError)
		return true, err
	}

	signInId := ctx.GetSessionId()
	if signInId == "" {
		signInId, err = NewSignInId()
		if err != nil {
			return fail("failed to generate sign-in id")
		}
		ctx.SetSessionId(signInId)
	}

	token := &Token{}
	token.Id = utils.GenerateRand64()
	token.SessionId = signInId
	token.UserDisplay = ctx.AuthUser().Display()
	token.UserId = ctx.AuthUser().GetID()
	token.UserLogin = ctx.AuthUser().Login()
	if ctx.GetTenancy() != nil {
		token.Tenancy = ctx.GetTenancy().GetID()
	}
	token.Type = a.ACCESS_TOKEN_NAME
	token.IssuedAt = time.Now().Unix()
	token.SetTTL(a.ACCESS_TOKEN_TTL_SECONDS)
	token.Parameters = ctx.StoreSessionParameters()

	ctx.SetAuthParameter(a.baseProtocolName, TagName, a.encryption.CurrentTag())
	ctx.SetAuthParameter(a.baseProtocolName, AccessTokenExpireName, utils.SerializeTime(token.Exp))
	err = a.encryption.SetAuthParameter(sctx, a.baseProtocolName, a.ACCESS_TOKEN_NAME, token, a.DIRECT_TOKEN_NAME)
	if err != nil {
		return fail("failed to encrypt token")
	}

	if a.options.Hook != nil {
		err = a.options.Hook.OnAuthenticated(sctx, true)
		if err != nil {
			return fail("failed in authentication hook")
		}
	}

	return true, nil
}

// NewSignInId makes the identifier of a sign-in.
func NewSignInId() (string, error) {
	b, err := crypt_utils.GenerateCryptoRand(16)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// GenStatelessToken mints a token of the user out of band, with a sign-in of its own.
func GenStatelessToken(sctx context.Context, cipher auth.AuthParameterEncryption,
	tenancyID string,
	user auth.User,
	expirationSeconds int,
	tokenType string,
	parameters ...map[string]string) (string, error) {

	ctx := op_context.OpContext[op_context.Context](sctx)
	c := ctx.TraceInMethod("GenStatelessToken")
	defer ctx.TraceOutMethod()

	if cipher == nil {
		c.SetMessage("token cipher is not initialized")
		return "", c.SetError(errors.New("nil cipher passed to GenStatelessToken"))
	}

	signInId, err := NewSignInId()
	if err != nil {
		c.SetMessage("failed to generate sign-in id")
		return "", c.SetError(err)
	}

	token := &Token{}
	token.Id = utils.GenerateRand64()
	token.SessionId = signInId
	token.UserDisplay = user.Display()
	token.UserId = user.GetID()
	token.UserLogin = user.Login()
	token.Tenancy = tenancyID
	token.IssuedAt = time.Now().Unix()
	token.SetTTL(expirationSeconds)
	token.Type = tokenType
	if len(parameters) > 0 {
		token.Parameters = parameters[0]
	}

	encoded, err := cipher.Encrypt(sctx, token)
	if err != nil {
		c.SetMessage("failed to encrypt token")
		return "", c.SetError(err)
	}

	return encoded, nil
}
