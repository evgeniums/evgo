package auth_login_phash

// Sign-in v2 (hss v2), a challenge-response in the shape of SCRAM-SHA-256 on top of K, the HMAC of the shared secret
// that v1 sends as it is. The server keeps StoredKey and ServerKey, which verify a client but do not let their holder
// sign in. Encodings are fixed, a client in another language computes the same bytes.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"

	"github.com/evgeniums/evgo/pkg/auth"
	"github.com/evgeniums/evgo/pkg/common"
	"github.com/evgeniums/evgo/pkg/crypt_utils"
	"github.com/evgeniums/evgo/pkg/generic_error"
	"github.com/evgeniums/evgo/pkg/op_context"
	"github.com/evgeniums/evgo/pkg/utils"
)

// ScramVersion is what a client puts in the VersionName parameter of negotiate to offer v2.
const ScramVersion = "2"

// NegotiatePurpose binds the negotiate token to its use: it is not accepted as an access token and the other way round.
const NegotiatePurpose = "evgo-login/hss2-negotiate"

// Auth parameters of v2.
const (
	VersionName         = "version"
	ServerNonceName     = "server-nonce"
	NegotiateTokenName  = "negotiate-token"
	ClientNonceName     = "client-nonce"
	GenerationName      = "generation"
	ProofName           = "proof"
	ServerSignatureName = "server-signature"
)

// TopicName is the auth parameter (header x-auth-topic) that tells apart logins of different parts of an application.
// Applications that do not have such parts leave it empty.
const TopicName = "topic"

const (
	// ServerNonceLength is the length of the nonce of the server.
	ServerNonceLength = 32
	// MinClientNonceLength and MaxClientNonceLength bound the nonce of the client.
	MinClientNonceLength = 16
	MaxClientNonceLength = 64
	// GenerationLength is the length of a sign-in generation, which can also be empty.
	GenerationLength = 16

	nonceCacheKey = "hss2-nonce/"
)

const authMessageLabel = "hss2"

// ScramKeys are what the server stores of the secret of a user.
type ScramKeys struct {
	StoredKey []byte
	ServerKey []byte
}

func hmacSha256(key []byte, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}

// ScramClientKey is HMAC(K, "Client Key").
func ScramClientKey(k []byte) []byte {
	return hmacSha256(k, []byte("Client Key"))
}

// DeriveScramKeys derives the keys of the server from K.
func DeriveScramKeys(k []byte) ScramKeys {
	storedKey := sha256.Sum256(ScramClientKey(k))
	return ScramKeys{
		StoredKey: storedKey[:],
		ServerKey: hmacSha256(k, []byte("Server Key")),
	}
}

// CheckK tells whether K, which v1 sends, belongs to the stored keys.
func (s ScramKeys) CheckK(k []byte) bool {
	storedKey := sha256.Sum256(ScramClientKey(k))
	return subtle.ConstantTimeCompare(storedKey[:], s.StoredKey) == 1
}

// AuthParams are what the proof of a sign-in is made over.
type AuthParams struct {
	Login       string
	Topic       string
	Salt        string
	ServerNonce []byte
	ClientNonce []byte
	// Generation is the one the client presents, empty when it has none.
	Generation []byte
}

func appendField(msg []byte, field []byte) []byte {
	msg = binary.BigEndian.AppendUint32(msg, uint32(len(field)))
	return append(msg, field...)
}

// AuthMessage is "hss2" followed by the fields, each prefixed with its length as a 4 bytes big-endian number.
func (p AuthParams) AuthMessage() []byte {
	msg := []byte(authMessageLabel)
	for _, field := range [][]byte{[]byte(p.Login), []byte(p.Topic), []byte(p.Salt), p.ServerNonce, p.ClientNonce, p.Generation} {
		msg = appendField(msg, field)
	}
	return msg
}

func xorBytes(a []byte, b []byte) []byte {
	out := make([]byte, len(a))
	subtle.XORBytes(out, a, b)
	return out
}

// ClientProof is ClientKey XOR HMAC(StoredKey, authMessage). It is what a client computes.
func ClientProof(k []byte, authMessage []byte) []byte {
	clientKey := ScramClientKey(k)
	storedKey := sha256.Sum256(clientKey)
	return xorBytes(clientKey, hmacSha256(storedKey[:], authMessage))
}

// CheckProof recovers ClientKey from the proof and compares its hash with StoredKey.
func (s ScramKeys) CheckProof(proof []byte, authMessage []byte) bool {
	if len(proof) != sha256.Size {
		return false
	}
	clientKey := xorBytes(proof, hmacSha256(s.StoredKey, authMessage))
	storedKey := sha256.Sum256(clientKey)
	return subtle.ConstantTimeCompare(storedKey[:], s.StoredKey) == 1
}

// ServerSignature proves to the client that the server knows ServerKey, and that the new generation is its own.
func (s ScramKeys) ServerSignature(authMessage []byte, newGeneration []byte) []byte {
	return hmacSha256(s.ServerKey, appendField(append([]byte(nil), authMessage...), newGeneration))
}

// UserWithScram is a user whose sign-in keys are stored.
type UserWithScram interface {
	// ScramKeys tells false when the user has none.
	ScramKeys() (ScramKeys, bool)
	// ScramOnly tells that the user has signed in with v2, so v1 is refused from then on.
	ScramOnly() bool
}

// Hss2Hook is implemented by the manager of users, when it records sign-ins of v2. It is called after the proof was
// checked, and may keep a sign-in generation: it gets the one that the client presented and returns the next one, or
// an empty one. It refuses the sign-in by returning an error, and sets the error code of the context itself.
type Hss2Hook interface {
	Hss2SignedIn(sctx context.Context, user auth.User, presentedGeneration []byte) (nextGeneration []byte, err error)
}

type negotiateToken struct {
	auth.ExpireToken
	Login string `json:"login"`
	Topic string `json:"topic,omitempty"`
	Nonce []byte `json:"nonce"`
}

type nonceItem struct {
	common.CreatedAtBase
}

// EnableScram makes the handler offer and accept v2. The cipher encrypts the negotiate tokens, it must be bound to a
// purpose of its own. It is asked for at each use, as the handler that holds the secrets may be initialized later.
// An application that has several instances of this handler enables all of them: the manager keeps one of those with
// the same protocol, whichever was initialized last.
func (l *LoginHandler) EnableScram(cipher func() auth.AuthParameterEncryption) {
	l.scramCipher = cipher
}

// offerScram adds the challenge of v2 to the answer of negotiate when the client offered v2. It is answered the same
// way for a login that exists and for one that does not.
func (l *LoginHandler) offerScram(sctx context.Context, login string) error {

	ctx := op_context.OpContext[auth.AuthContext](sctx)
	if l.scramCipher == nil || ctx.GetAuthParameter(l.Protocol(), VersionName) != ScramVersion {
		return nil
	}

	nonce, err := crypt_utils.GenerateCryptoRand(ServerNonceLength)
	if err != nil {
		return err
	}
	token := &negotiateToken{Login: login, Topic: ctx.GetAuthParameter("", TopicName), Nonce: nonce}
	token.SetTTL(l.HSS2_TOKEN_TTL_SECONDS)
	encrypted, err := l.scramCipher().Encrypt(sctx, token)
	if err != nil {
		return err
	}

	ctx.SetAuthParameter(l.Protocol(), ServerNonceName, utils.Base64Encode(nonce))
	ctx.SetAuthParameter(l.Protocol(), NegotiateTokenName, encrypted)
	return nil
}

// useNonce marks the nonce of a negotiate token as used and tells false if it was already. The lock makes the check
// and the mark one step in this process; servers of a cluster share the marks through the cache.
func (l *LoginHandler) useNonce(sctx context.Context, nonce []byte) (bool, error) {

	ctx := op_context.OpContext[op_context.Context](sctx)
	key := nonceCacheKey + hex.EncodeToString(nonce)

	l.nonceMutex.Lock()
	defer l.nonceMutex.Unlock()

	found, err := ctx.Cache().Get(key, &nonceItem{})
	if err != nil || found {
		return false, err
	}
	item := &nonceItem{}
	item.InitCreatedAt()
	// a token is refused as expired after its time to live, so the mark is not needed any longer
	return true, ctx.Cache().Set(key, item, l.HSS2_TOKEN_TTL_SECONDS+1)
}

// handleScramLogin checks the proof of a v2 sign-in.
func (l *LoginHandler) handleScramLogin(sctx context.Context, login string, delayCacheKey string, delayItem *LoginDelay) (bool, error) {

	// setup
	ctx := op_context.OpContext[auth.AuthContext](sctx)
	c := ctx.TraceInMethod("LoginHandler.handleScramLogin")
	var err error
	onExit := func() {
		if err != nil {
			c.SetError(err)
		}
		ctx.TraceOutMethod()
	}
	defer onExit()

	fail := func(message string) (bool, error) {
		err = errors.New(message)
		ctx.SetGenericErrorCode(ErrorCodeLoginFailed)
		return true, err
	}
	// refuse also delays the next attempt, as a wrong password does
	refuse := func(message string) (bool, error) {
		l.setDelay(sctx, c, delayCacheKey, delayItem)
		return fail(message)
	}
	internal := func(message string, cause error) (bool, error) {
		c.SetMessage(message)
		err = cause
		ctx.SetGenericErrorCode(generic_error.ErrorCodeInternalServerError)
		return true, err
	}

	// read parameters
	decode := func(name string) ([]byte, bool) {
		value, err := utils.Base64Decode(ctx.GetAuthParameter(l.Protocol(), name))
		return value, err == nil
	}
	proof, okProof := decode(ProofName)
	clientNonce, okNonce := decode(ClientNonceName)
	generation, okGeneration := decode(GenerationName)
	if !okProof || !okNonce || !okGeneration ||
		len(clientNonce) < MinClientNonceLength || len(clientNonce) > MaxClientNonceLength ||
		(len(generation) != 0 && len(generation) != GenerationLength) {
		return fail("invalid parameters of sign-in")
	}

	// check the negotiate token
	token := &negotiateToken{}
	exists, decodeErr := l.scramCipher().DecodeAuthParameter(sctx, "hss2-negotiate", ctx.GetAuthParameter(l.Protocol(), NegotiateTokenName), token)
	if !exists || decodeErr != nil {
		return fail("invalid negotiate token")
	}
	topic := ctx.GetAuthParameter("", TopicName)
	if token.Expired() {
		return fail("negotiate token expired")
	}
	if token.Login != login || token.Topic != topic {
		return fail("negotiate token of another login")
	}
	fresh, cacheErr := l.useNonce(sctx, token.Nonce)
	if cacheErr != nil {
		return internal("failed to mark nonce as used", cacheErr)
	}
	if !fresh {
		return fail("negotiate token was already used")
	}

	// load user
	dbUser, findErr := l.users.AuthUserManager().FindAuthUser(sctx, login)
	if findErr != nil {
		return internal("failed to load user", findErr)
	}
	if dbUser == nil {
		return refuse("user not found")
	}
	ctx.SetLoggerField("user", dbUser.Display())
	if dbUser.IsBlocked() {
		return refuse("login blocked")
	}
	scramUser, ok := dbUser.(UserWithScram)
	phashUser, okPhash := dbUser.(UserWithPassword)
	if !ok || !okPhash {
		return refuse("user does not support v2")
	}
	keys, ok := scramUser.ScramKeys()
	if !ok {
		return refuse("user has no keys of v2")
	}

	// check the proof
	params := AuthParams{Login: login, Topic: topic, Salt: phashUser.PasswordSalt(),
		ServerNonce: token.Nonce, ClientNonce: clientNonce, Generation: generation}
	authMessage := params.AuthMessage()
	if !keys.CheckProof(proof, authMessage) {
		return refuse("invalid password")
	}

	// set context user
	ctx.SetAuthUser(dbUser)
	err = l.users.AuthUserManager().FillAuthUser(sctx)
	if err != nil {
		c.SetMessage("failed to fill auth user")
		return true, err
	}

	// the sign-in is recorded last, so that nothing above can lose the generation it returns
	var nextGeneration []byte
	if hook, ok := l.users.(Hss2Hook); ok {
		nextGeneration, err = hook.Hss2SignedIn(sctx, dbUser, generation)
		if err != nil {
			ctx.SetAuthUser(nil)
			if ctx.GenericError() == nil {
				ctx.SetGenericErrorCode(generic_error.ErrorCodeInternalServerError)
			}
			return true, err
		}
	}

	ctx.SetAuthParameter(l.Protocol(), ServerSignatureName, utils.Base64Encode(keys.ServerSignature(authMessage, nextGeneration)))
	ctx.SetAuthParameter(l.Protocol(), GenerationName, utils.Base64Encode(nextGeneration))

	return true, nil
}
