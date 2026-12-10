package auth_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/evgeniums/evgo/pkg/api/bare_bones_server"
	"github.com/evgeniums/evgo/pkg/app_context"
	"github.com/evgeniums/evgo/pkg/auth"
	"github.com/evgeniums/evgo/pkg/auth/auth_methods/auth_login_phash"
	"github.com/evgeniums/evgo/pkg/auth/auth_methods/auth_token"
	"github.com/evgeniums/evgo/pkg/message/message_json"
	"github.com/evgeniums/evgo/pkg/multitenancy/tenancy_manager"
	"github.com/evgeniums/evgo/pkg/signature"
	"github.com/evgeniums/evgo/pkg/sms/sms_provider_factory"
	"github.com/evgeniums/evgo/pkg/test_utils"
	"github.com/evgeniums/evgo/pkg/user/user_session_default"
	"github.com/evgeniums/evgo/pkg/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testHooks struct {
	signIns  int
	requests int
	revoked  bool
}

func (h *testHooks) OnAuthenticated(sctx context.Context, signIn bool) error {
	if signIn {
		h.signIns++
	} else {
		h.requests++
	}
	return nil
}

func (h *testHooks) TokenValid(sctx context.Context, user auth.User, signInId string, issuedAt time.Time) (bool, error) {
	return !h.revoked, nil
}

type statelessEnv struct {
	app    app_context.Context
	users  *user_session_default.Users
	server bare_bones_server.Server
	sctx   context.Context
	hooks  *testHooks
	cipher auth.AuthParameterEncryption
}

func initStateless(t *testing.T) *statelessEnv {
	app, _ := test_utils.InitAppContext(t, testDir, dbModels(), "auth_stateless_test.jsonc")

	users := user_session_default.NewUsers()
	users.Init(app.Validator())

	signatureManager := signature.NewSignatureManager()
	require.NoError(t, signatureManager.Init(app.Cfg(), app.Logger(), app.Validator()))

	hooks := &testHooks{}
	server := bare_bones_server.New(users, bare_bones_server.Config{SmsProviders: &sms_provider_factory.MockFactory{},
		SignatureManager: signatureManager,
		StatelessTokens:  &auth_token.StatelessOptions{Hook: hooks, Revocation: hooks}})
	// the sms and signature methods of the sample config need no sessions of their own
	require.NoErrorf(t, server.Init(app, &tenancy_manager.TenancyManager{}), "failed to init auth server")

	handler := auth_token.NewStateless(users)
	require.NoError(t, handler.Init(app.Cfg(), app.Logger(), app.Validator(), "server.auth.manager.methods.evgo-token"))

	_, sctx := test_utils.SimpleOpContext(app, t.Name())

	return &statelessEnv{app: app, users: users, server: server, sctx: sctx, hooks: hooks, cipher: handler.Cipher()}
}

func (e *statelessEnv) client(t *testing.T) *test_utils.HttpClient {
	return test_utils.PrepareHttpClient(t, test_utils.BBGinEngine(t, e.server))
}

// salt is the first step of a sign-in.
func salt(t *testing.T, client *test_utils.HttpClient, login string) string {
	resp := client.Post("/auth/login", nil, map[string]string{"x-evgo-login": login})
	test_utils.CheckResponse(t, resp, &test_utils.Expected{HttpCode: http.StatusUnauthorized, Error: auth_login_phash.ErrorCodeCredentialsRequired})
	value := resp.Object.Header().Get("x-evgo-login-salt")
	require.NotEmpty(t, value)
	return value
}

func signIn(t *testing.T, client *test_utils.HttpClient, login string, password string) {
	phash := auth_login_phash.PasswordHash(password, salt(t, client, login))
	resp := client.Post("/auth/login", nil, map[string]string{"x-evgo-login": login, "x-evgo-login-phash": phash})
	test_utils.CheckResponse(t, resp, &test_utils.Expected{HttpCode: http.StatusOK})
	require.NotEmpty(t, client.AccessToken)
	assert.Empty(t, resp.Object.Header().Get("x-evgo-token-refresh"), "a stateless sign-in issues no refresh token")
}

func checkLogged(t *testing.T, client *test_utils.HttpClient, errorCode ...string) {
	resp := client.Get("/status/logged", nil)
	if len(errorCode) == 0 {
		test_utils.CheckResponse(t, resp, &test_utils.Expected{Message: `{"status":"success"}`})
		return
	}
	test_utils.CheckResponse(t, resp, &test_utils.Expected{Error: errorCode[0], HttpCode: http.StatusUnauthorized})
}

func TestStatelessToken(t *testing.T) {
	env := initStateless(t)
	defer env.app.Close()

	login, password := "stateless1", "password1"
	user1, err := env.users.Add(env.sctx, login, password)
	require.NoError(t, err)

	client := env.client(t)
	other := env.client(t)

	signIn(t, client, login, password)
	signIn(t, other, login, password)
	assert.NotEqual(t, client.AccessToken, other.AccessToken)
	assert.Equal(t, 2, env.hooks.signIns)

	token := client.AccessToken
	checkLogged(t, client)
	assert.Equal(t, 1, env.hooks.requests)
	assert.Equal(t, token, client.AccessToken, "a token is not prolonged")

	// no sessions are stored
	sessions := make([]user_session_default.UserSession, 0)
	_, err = env.users.SessionManager().GetSessions(env.sctx, nil, &sessions)
	require.NoError(t, err)
	assert.Empty(t, sessions)

	// refresh is not there
	resp := client.Post("/auth/refresh", nil)
	assert.Equal(t, http.StatusUnauthorized, resp.Code)

	// sign-out ends the tokens of this sign-in only
	client.Logout()
	checkLogged(t, client, auth_token.ErrorCodeSessionExpired)
	checkLogged(t, other)

	// revocation
	env.hooks.revoked = true
	checkLogged(t, other, auth_token.ErrorCodeSessionExpired)
	env.hooks.revoked = false

	// a token minted out of band
	manual := env.client(t)
	manual.AccessToken, err = auth_token.GenStatelessToken(env.sctx, env.cipher, "", user1, 60, auth_token.AccessTokenName)
	require.NoError(t, err)
	checkLogged(t, manual)

	manual.AccessToken, err = auth_token.GenStatelessToken(env.sctx, env.cipher, "", user1, 60, auth_token.RefreshTokenName)
	require.NoError(t, err)
	checkLogged(t, manual, auth_token.ErrorCodeInvalidToken)

	// a token with no login, as of the session based method
	manual.AccessToken, err = env.cipher.Encrypt(env.sctx, &auth_token.Token{ExpireToken: auth.ExpireToken{Exp: time.Now().Add(time.Hour)}, Type: auth_token.AccessTokenName, SessionId: "s1"})
	require.NoError(t, err)
	checkLogged(t, manual, auth_token.ErrorCodeTokenExpired)

	manual.AccessToken = "bm90IGEgdG9rZW4gYXQgYWxsIGJ1dCBsb25nIGVub3VnaCBmb3IgYSBzYWx0"
	checkLogged(t, manual, auth_token.ErrorCodeTokenExpired)

	// blocked user
	require.NoError(t, env.users.SetBlocked(env.sctx, login, true, true))
	checkLogged(t, other, auth_token.ErrorCodeSessionExpired)
	require.NoError(t, env.users.SetBlocked(env.sctx, login, false, true))
	checkLogged(t, other)

	// expired
	env.app.Logger().Info("waiting for the token to expire")
	time.Sleep(4 * time.Second)
	other.UpdateCsrfToken()
	checkLogged(t, other, auth_token.ErrorCodeTokenExpired)
}

func TestFakeSaltIsStable(t *testing.T) {
	env := initStateless(t)
	defer env.app.Close()

	client := env.client(t)
	first := salt(t, client, "nobody1")
	assert.Equal(t, first, salt(t, client, "nobody1"))
	assert.NotEqual(t, first, salt(t, client, "nobody2"))
	assert.Len(t, first, 16)
}

func cipherWith(secret string, purpose string, previous ...auth.PreviousSecret) *auth.AuthParameterEncryptionBase {
	c := &auth.AuthParameterEncryptionBase{}
	c.SECRET = secret
	c.PREVIOUS_SECRETS = previous
	c.PBKDF2_ITERATIONS = 256
	c.SALT_SIZE = 8
	c.Serializer = &message_json.JsonSerializer{}
	c.StringCoding = &utils.Base64StringCoding{}
	if purpose != "" {
		c.UseHkdf()
		c.SetPurpose(purpose)
	}
	return c
}

func TestParameterCipher(t *testing.T) {
	env := initStateless(t)
	defer env.app.Close()

	decrypts := func(c *auth.AuthParameterEncryptionBase, value string) bool {
		obj := map[string]string{}
		_, err := c.DecodeAuthParameter(env.sctx, "p", value, &obj)
		return err == nil && obj["a"] == "b"
	}
	encrypt := func(c *auth.AuthParameterEncryptionBase) string {
		value, err := c.Encrypt(env.sctx, map[string]string{"a": "b"})
		require.NoError(t, err)
		return value
	}

	one := cipherWith("secret-one", "purpose")
	value := encrypt(one)
	assert.True(t, decrypts(one, value))
	assert.False(t, decrypts(cipherWith("secret-one", "other purpose"), value))
	assert.False(t, decrypts(cipherWith("secret-one", ""), value))
	assert.False(t, decrypts(cipherWith("secret-two", "purpose"), value))

	// after a rotation the old secret still decrypts and encrypts nothing
	rotated := cipherWith("secret-two", "purpose", auth.PreviousSecret{TAG: "1", SECRET: "secret-one"})
	assert.True(t, decrypts(rotated, value))
	assert.False(t, decrypts(one, encrypt(rotated)))
}
