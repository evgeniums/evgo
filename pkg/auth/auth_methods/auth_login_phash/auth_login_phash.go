package auth_login_phash

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"sync"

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

const LoginProtocol = "evgo-login"
const XLoginName = "x-evgo-login"
const SaltName = "salt"
const PasswordHashName = "phash"
const XPhashName = "x-evgo-login-phash"

const DelayCacheKey = "login-delay"

// FakeSaltPurpose is the purpose of the key of fake salts, when it is derived from another secret.
const FakeSaltPurpose = "evgo-login/fake-salt"

type LoginDelay struct {
	common.CreatedAtBase
}

type UserWithPassword interface {
	PasswordHash() string
	PasswordSalt() string
}

type User interface {
	UserWithPassword
	SetPassword(string)
}

type UserBase struct {
	PASSWORD_HASH string `json:"-" hidden:"true"`
	PASSWORD_SALT string `json:"-" hidden:"true"`
}

func (u *UserBase) PasswordHash() string {
	return u.PASSWORD_HASH
}

func (u *UserBase) PasswordSalt() string {
	return u.PASSWORD_SALT
}

func (u *UserBase) SetPassword(password string) {
	u.PASSWORD_SALT = crypt_utils.GenerateString()
	u.PASSWORD_HASH = PasswordHash(password, u.PASSWORD_SALT)
}

type LoginHandlerConfig struct {
	THROTTLE_DELAY_SECONDS int    `default:"2" validate:"gt=0"`
	NEGOTIATE_PATH         string `default:"/auth/negotiate"`

	// FAKE_SALT_SECRET derives the salt answered for an unknown login, so that it does not change between
	// calls as a real one does not. Empty: the key of SetFakeSaltSource, else a random one per process, and then
	// the same value is to be set on all servers of a cluster.
	FAKE_SALT_SECRET string `mask:"true"`

	// HSS2_TOKEN_TTL_SECONDS is how long a client has to answer the challenge of sign-in v2.
	HSS2_TOKEN_TTL_SECONDS int `default:"60" validate:"gt=0"`
}

// Auth handler for login processing. The AuthTokenHandler MUST ALWAYS follow this handler in session scheme with AND conjunction.
type LoginHandler struct {
	LoginHandlerConfig
	auth.AuthHandlerBase
	users auth_session.WithAuthUserManager

	fakeSaltKey    []byte
	fakeSaltSource func() []byte

	// scramCipher is set when the handler supports sign-in v2, see EnableScram.
	scramCipher func() auth.AuthParameterEncryption
	nonceMutex  sync.Mutex
}

func New(users auth_session.WithAuthUserManager) *LoginHandler {
	l := &LoginHandler{}
	l.users = users
	return l
}

func (l *LoginHandler) Config() interface{} {
	return &l.LoginHandlerConfig
}

func (l *LoginHandler) Init(cfg config.Config, log logger.Logger, vld validator.Validator, configPath ...string) error {

	l.AuthHandlerBase.Init(LoginProtocol)

	path := utils.OptionalArg("auth.methods.login_phash", configPath...)
	err := object_config.LoadLogValidate(cfg, log, vld, l, path)
	if err != nil {
		return log.PushFatalStack("failed to load configuration of auth login_phash handler", err)
	}

	l.fakeSaltKey = []byte(l.FAKE_SALT_SECRET)
	if len(l.fakeSaltKey) == 0 {
		l.fakeSaltKey, err = crypt_utils.GenerateCryptoRand(32)
		if err != nil {
			return log.PushFatalStack("failed to generate key of fake salts", err)
		}
	}

	return nil
}

const ErrorCodeLoginFailed = "login_failed"
const ErrorCodeCredentialsRequired = "login_credentials_required"
const ErrorCodeWaitRetry = "wait_retry"

// ErrorCodeSigninProtocolOutdated refuses v1 of a user who has signed in with v2: the application is to be updated.
const ErrorCodeSigninProtocolOutdated = "signin_protocol_outdated"

var ErrorDescriptions = map[string]string{
	ErrorCodeLoginFailed:         "Invalid login or password",
	ErrorCodeCredentialsRequired: "Credentials hash must be provided in request",
	ErrorCodeWaitRetry:           "Retry later",

	ErrorCodeSigninProtocolOutdated: "This version of the application can not sign in to this account, update it",
}

var ErrorProtocolCodes = map[string]int{
	ErrorCodeLoginFailed:         http.StatusUnauthorized,
	ErrorCodeCredentialsRequired: http.StatusUnauthorized,
	ErrorCodeWaitRetry:           http.StatusTooManyRequests,

	ErrorCodeSigninProtocolOutdated: http.StatusForbidden,
}

func (l *LoginHandler) ErrorDescriptions() map[string]string {
	return ErrorDescriptions
}

func (l *LoginHandler) ErrorProtocolCodes() map[string]int {
	return ErrorProtocolCodes
}

func IsLoginError(err generic_error.Error) bool {
	if err == nil {
		return false
	}
	_, found := ErrorDescriptions[err.Code()]
	return found
}

func (l *LoginHandler) Handle(sctx context.Context) (bool, error) {

	// setup
	ctx := op_context.OpContext[auth.AuthContext](sctx)
	c := ctx.TraceInMethod("LoginHandler.Handle")
	var err error
	onExit := func() {
		if err != nil {
			c.SetError(err)
		}
		ctx.TraceOutMethod()
	}
	defer onExit()

	// get password hash from request
	phash := ctx.GetAuthParameter(l.Protocol(), PasswordHashName)
	path := ctx.GetRequestPath()
	negotiate := path == l.NEGOTIATE_PATH
	checkPhash := phash != ""

	// get login from request
	login := ctx.GetAuthParameter(l.Protocol(), XLoginName, true)
	if login == "" {
		return false, nil
	}
	ctx.SetLoggerField("login", login)
	err = l.users.AuthUserManager().ValidateLogin(login)
	if err != nil {
		err = errors.New("invalid login format")
		if checkPhash {
			ctx.SetGenericErrorCode(ErrorCodeLoginFailed)
			return true, err
		}
		ctx.Logger().Warn("invalid login format")

		// forward client to second step anyway with fake salt
		ctx.SetAuthParameter(l.Protocol(), SaltName, l.fakeSalt(login))
		if !negotiate {
			ctx.SetGenericErrorCode(ErrorCodeCredentialsRequired)
			return true, err
		}
		err = l.offerScram(sctx, login)
		if err != nil {
			ctx.SetGenericErrorCode(generic_error.ErrorCodeInternalServerError)
			return true, err
		}
		return true, nil
	}

	// check delay expired
	delayCacheKey := l.delayCacheKey(login)
	delayItem := &LoginDelay{}
	found, err := ctx.Cache().Get(delayCacheKey, delayItem)
	if err != nil {
		c.SetMessage("failed to get delay item from cache")
		ctx.SetGenericErrorCode(generic_error.ErrorCodeInternalServerError)
		return true, err
	}
	if found {
		// throttle login
		err = errors.New("wait for delay")
		ctx.SetGenericErrorCode(ErrorCodeWaitRetry)
		return true, err
	}

	// the second step of sign-in v2
	if !negotiate && l.scramCipher != nil && ctx.GetAuthParameter(l.Protocol(), ProofName) != "" {
		var found bool
		found, err = l.handleScramLogin(sctx, login, delayCacheKey, delayItem)
		return found, err
	}

	// load user
	dbUser, err := l.users.AuthUserManager().FindAuthUser(sctx, login)
	if err != nil {
		err = errors.New("failed to load user")
		ctx.SetGenericErrorCode(generic_error.ErrorCodeInternalServerError)
		return true, err
	}
	if dbUser == nil {
		err = errors.New("user not found")
		if checkPhash {
			l.setDelay(sctx, c, delayCacheKey, delayItem)
			ctx.SetGenericErrorCode(ErrorCodeLoginFailed)
			return true, err
		}
		ctx.Logger().Warn("unknown user")

		// forward client to second step anyway with fake salt
		ctx.SetAuthParameter(l.Protocol(), SaltName, l.fakeSalt(login))
		if !negotiate {
			ctx.SetGenericErrorCode(ErrorCodeCredentialsRequired)
			return true, err
		}
		err = l.offerScram(sctx, login)
		if err != nil {
			ctx.SetGenericErrorCode(generic_error.ErrorCodeInternalServerError)
			return true, err
		}
		return true, nil
	}
	ctx.SetLoggerField("user", dbUser.Display())

	// check if user blocked
	if dbUser.IsBlocked() {
		err = errors.New("login blocked")
		ctx.SetGenericErrorCode(ErrorCodeLoginFailed)
		l.setDelay(sctx, c, delayCacheKey, delayItem)
		return true, err
	}

	// user must be of User interface
	phashUser, ok := dbUser.(UserWithPassword)
	if !ok {
		err = errors.New("user must be of auth_login_phash.User interface")
		ctx.SetGenericErrorCode(generic_error.ErrorCodeInternalServerError)
		return true, err
	}

	// extract user salt
	salt := phashUser.PasswordSalt()

	// check password hash
	if checkPhash {

		// check password hash, through the stored keys if the user has them
		var scramOnly bool
		scramUser, isScram := dbUser.(UserWithScram)
		keys, hasKeys := ScramKeys{}, false
		if isScram {
			keys, hasKeys = scramUser.ScramKeys()
		}
		if hasKeys {
			k, decodeErr := utils.Base64Decode(phash)
			if decodeErr != nil || !keys.CheckK(k) {
				err = errors.New("invalid password")
			}
			scramOnly = scramUser.ScramOnly()
		} else {
			err = CheckPasswordHash(phashUser.PasswordHash(), phash)
		}
		if err != nil {
			err = errors.New("invalid password")
			ctx.SetGenericErrorCode(ErrorCodeLoginFailed)
			l.setDelay(sctx, c, delayCacheKey, delayItem)
			return true, err
		}
		// told only after the password is right, so that it does not reveal which logins use v2
		if scramOnly {
			err = errors.New("sign-in v1 of a user of v2")
			ctx.SetGenericErrorCode(ErrorCodeSigninProtocolOutdated)
			return true, err
		}

		// set context user
		ctx.SetAuthUser(dbUser)

		// fill auth user
		err = l.users.AuthUserManager().FillAuthUser(sctx)
		if err != nil {
			c.SetMessage("failed to fill auth user")
			return true, err
		}

		// done
		return true, nil
	}

	// add salt to auth parameters
	ctx.SetAuthParameter(l.Protocol(), SaltName, salt)
	if !negotiate {
		err = errors.New("credentials not provided")
		ctx.SetGenericErrorCode(ErrorCodeCredentialsRequired)
		return true, err
	}

	err = l.offerScram(sctx, login)
	if err != nil {
		ctx.SetGenericErrorCode(generic_error.ErrorCodeInternalServerError)
		return true, err
	}

	// done negotiate
	return true, nil
}

// SetFakeSaltSource gives the key of fake salts for when FAKE_SALT_SECRET is empty. It is to come from a secret that
// all servers of a cluster share and that a restart keeps. It is asked for at each use, as the handler that holds the
// secret may be initialized later.
func (l *LoginHandler) SetFakeSaltSource(source func() []byte) {
	l.fakeSaltSource = source
}

// fakeSalt looks like a salt of SetPassword and is the same for the same login.
func (l *LoginHandler) fakeSalt(login string) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	key := l.fakeSaltKey
	if l.FAKE_SALT_SECRET == "" && l.fakeSaltSource != nil {
		key = l.fakeSaltSource()
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(login))
	sum := mac.Sum(nil)
	salt := make([]byte, 16)
	for i := range salt {
		salt[i] = alphabet[int(sum[i])%len(alphabet)]
	}
	return string(salt)
}

func (l *LoginHandler) delayCacheKey(userId string) string {
	return fmt.Sprintf("%s/%s", DelayCacheKey, userId)
}

func (l *LoginHandler) setDelay(sctx context.Context, c op_context.CallContext, delayCacheKey string, delayItem *LoginDelay) {
	if l.THROTTLE_DELAY_SECONDS != 0 {
		delayItem.InitCreatedAt()
		ctx := op_context.OpContext[op_context.Context](sctx)
		err1 := ctx.Cache().Set(delayCacheKey, delayItem, l.THROTTLE_DELAY_SECONDS)
		if err1 != nil {
			c.Logger().Error("failed to save delay item in cache", err1)
		}
	}
}

func PasswordHash(password string, salt string) string {
	h := crypt_utils.NewHmac(password)
	return h.CalcStrStr(salt)
}

func CheckHmac(password string, nonce string, phash string) error {
	m := crypt_utils.NewHmac(password)
	m.CalcStr([]byte(nonce))
	err := m.CheckStr(phash)
	return err
}

func CheckPasswordHash(passwordHash string, phash string) error {
	if !crypt_utils.HashEqual(passwordHash, phash) {
		return errors.New("invalid password")
	}
	return nil
}
