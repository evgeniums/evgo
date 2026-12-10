package auth

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/evgeniums/evgo/pkg/config"
	"github.com/evgeniums/evgo/pkg/config/object_config"
	"github.com/evgeniums/evgo/pkg/crypt_utils"
	"github.com/evgeniums/evgo/pkg/logger"
	"github.com/evgeniums/evgo/pkg/message"
	"github.com/evgeniums/evgo/pkg/message/message_json"
	"github.com/evgeniums/evgo/pkg/op_context"
	"github.com/evgeniums/evgo/pkg/utils"
	"github.com/evgeniums/evgo/pkg/validator"
	"golang.org/x/crypto/hkdf"
)

type AuthParameterEncryption interface {
	Encrypt(sctx context.Context, obj interface{}) (string, error)
	SetAuthParameter(sctx context.Context, authMethodProtocol string, name string, obj interface{}, directKeyName ...bool) error
	GetAuthParameter(sctx context.Context, authMethodProtocol string, name string, obj interface{}, tag string, directKeyName ...bool) (bool, error)

	DecodeAuthParameter(sctx context.Context, name string, value string, obj interface{}, tag ...string) (bool, error)
	EncodeAuthParameter(sctx context.Context, name string, obj interface{}) (string, error)

	CurrentTag() string
}

// PreviousSecret is a secret that was current before a rotation. What it encrypted is still accepted,
// nothing new is encrypted with it.
type PreviousSecret struct {
	TAG    string
	SECRET string `mask:"true"`
}

// The secret is taken from the environment variable named SECRET_ENV, else from the file SECRET_FILE,
// else from SECRET. A variable or a file that is configured but empty is an error, not a fallback.
type AuthParameterEncryptionBaseConfig struct {
	SECRET            string `mask:"true"`
	SECRET_FILE       string
	SECRET_ENV        string
	PREVIOUS_SECRETS  []PreviousSecret `mask:"true"`
	PBKDF2_ITERATIONS uint             `default:"256"`
	SALT_SIZE         int              `default:"8" validate:"lte=32,gte=4"`
	TAG               string
}

type AuthParameterEncryptionBase struct {
	AuthParameterEncryptionBaseConfig
	Serializer   message.Serializer
	StringCoding utils.StringCoding

	hkdf    bool
	purpose []byte
}

const hkdfInfo = "evgo auth parameter"

const derivedKeyInfo = "evgo auth derived key "

// UseHkdf derives keys with HKDF instead of PBKDF2. The secret must be a random value, not a password.
func (a *AuthParameterEncryptionBase) UseHkdf() {
	a.hkdf = true
}

// SetPurpose binds everything encrypted to the purpose: it is not accepted by an instance with another one.
func (a *AuthParameterEncryptionBase) SetPurpose(purpose string) {
	a.purpose = []byte(purpose)
}

// DeriveKey derives a key of 32 bytes from the current secret, for a use other than encryption: it is the same for the
// same secret and purpose, and tells nothing about the keys of other purposes. The secret must be a random value.
func (a *AuthParameterEncryptionBase) DeriveKey(purpose string) []byte {
	key := make([]byte, sha256.Size)
	// reading up to 255 hash sizes from HKDF cannot fail
	_, _ = io.ReadFull(hkdf.New(sha256.New, []byte(a.SECRET), nil, []byte(derivedKeyInfo+purpose)), key)
	return key
}

// SecretLength of the current secret.
func (a *AuthParameterEncryptionBase) SecretLength() int {
	return len(a.SECRET)
}

func (a *AuthParameterEncryptionBase) Config() interface{} {
	return &a.AuthParameterEncryptionBaseConfig
}

func (a *AuthParameterEncryptionBase) Init(cfg config.Config, log logger.Logger, vld validator.Validator, configPath ...string) error {
	a.Serializer = &message_json.JsonSerializer{}
	a.StringCoding = &utils.Base64StringCoding{}

	err := object_config.LoadLogValidate(cfg, log, vld, a, "auth.params_encryption", configPath...)
	if err != nil {
		return log.PushFatalStack("failed to load configuration of auth parameters encryption", err)
	}

	err = a.resolveSecret()
	if err != nil {
		return log.PushFatalStack("failed to load secret of auth parameters encryption", err)
	}
	return nil
}

func (a *AuthParameterEncryptionBase) resolveSecret() error {

	if a.SECRET_ENV != "" {
		a.SECRET = strings.TrimSpace(os.Getenv(a.SECRET_ENV))
		if a.SECRET == "" {
			return errors.New("environment variable of the secret is empty: " + a.SECRET_ENV)
		}
	} else if a.SECRET_FILE != "" {
		data, err := os.ReadFile(a.SECRET_FILE)
		if err != nil {
			return err
		}
		a.SECRET = strings.TrimSpace(string(data))
		if a.SECRET == "" {
			return errors.New("secret file is empty: " + a.SECRET_FILE)
		}
	}

	if a.SECRET == "" {
		return errors.New("secret is not configured")
	}
	for _, previous := range a.PREVIOUS_SECRETS {
		if previous.SECRET == "" {
			return errors.New("empty secret in previous_secrets")
		}
	}
	return nil
}

func (a *AuthParameterEncryptionBase) createCipher(secret string, salt []byte) (*crypt_utils.AEAD, error) {
	pbkdfCfg := crypt_utils.DefaultPbkdfConfig()
	pbkdfCfg.Iter = int(a.PBKDF2_ITERATIONS)
	aeadCfg := crypt_utils.DefaultAEADConfig(pbkdfCfg)

	if a.hkdf {
		aeadCfg.DeriveKey = func(password []byte, salt []byte, keySize int) []byte {
			key := make([]byte, keySize)
			// reading up to 255 hash sizes from HKDF cannot fail
			_, _ = io.ReadFull(hkdf.New(sha256.New, password, salt, []byte(hkdfInfo)), key)
			return key
		}
	}

	return crypt_utils.NewAEAD(secret, salt, aeadCfg)
}

// decryptionSecrets lists the secrets to try: those of the given tag first.
func (a *AuthParameterEncryptionBase) decryptionSecrets(tag string) []string {
	secrets := make([]string, 0, len(a.PREVIOUS_SECRETS)+1)
	secrets = append(secrets, a.SECRET)
	for _, previous := range a.PREVIOUS_SECRETS {
		if tag != "" && previous.TAG == tag {
			secrets = append([]string{previous.SECRET}, secrets...)
		} else {
			secrets = append(secrets, previous.SECRET)
		}
	}
	return secrets
}

func (a *AuthParameterEncryptionBase) EncodeAuthParameter(sctx context.Context, name string, obj interface{}) (string, error) {

	// setup
	ctx := op_context.OpContext[op_context.Context](sctx)
	c := ctx.TraceInMethod("AuthParameterEncryptionBase.EncodeAuthParameter", logger.Fields{"name": name})
	var err error
	onExit := func() {
		if err != nil {
			c.SetError(err)
		}
		ctx.TraceOutMethod()
	}
	defer onExit()

	// encode data to string
	data, err := a.Encrypt(sctx, obj)
	if err != nil {
		c.SetMessage("failed to encrypt")
		return "", err
	}

	// done
	return data, nil
}

func (a *AuthParameterEncryptionBase) SetAuthParameter(sctx context.Context, authMethodProtocol string, name string, obj interface{}, directKeyName ...bool) error {

	// encode
	ctx := op_context.OpContext[AuthContext](sctx)
	data, err := a.EncodeAuthParameter(sctx, name, obj)
	if err != nil {
		return err
	}

	// write result to  auth parameter
	ctx.SetAuthParameter(authMethodProtocol, name, data, directKeyName...)

	// done
	return nil
}

func EncodeAndSetBearer(sctx context.Context, enc AuthParameterEncryption, obj interface{}) error {
	value, err := enc.EncodeAuthParameter(sctx, AuthorizationBearer, obj)
	if err != nil {
		return err
	}
	ctx := op_context.OpContext[AuthContext](sctx)
	SetAuthBearer(ctx, value)
	return nil
}

func (a *AuthParameterEncryptionBase) GetAuthParameter(sctx context.Context, authMethodProtocol string, name string, obj interface{}, tag string, directKeyName ...bool) (bool, error) {

	// read auth parameter
	ctx := op_context.OpContext[AuthContext](sctx)
	data := ctx.GetAuthParameter(authMethodProtocol, name, directKeyName...)
	if data == "" {
		return false, nil
	}
	return a.DecodeAuthParameter(sctx, name, data, obj, tag)
}

func (a *AuthParameterEncryptionBase) DecodeAuthParameter(sctx context.Context, name string, value string, obj interface{}, tag ...string) (bool, error) {

	// setup
	ctx := op_context.OpContext[op_context.Context](sctx)
	c := ctx.TraceInMethod("AuthParameterEncryptionBase.DecodeAuthParameter", logger.Fields{"name": name})
	var err error
	onExit := func() {
		if err != nil {
			c.SetError(err)
		}
		ctx.TraceOutMethod()
	}
	defer onExit()

	// decode data
	ciphertext, err := a.StringCoding.Decode(value)
	if err != nil {
		c.SetMessage("failed to decode data")
		return true, err
	}

	// split data to salt and ciphertext
	if len(ciphertext) < a.SALT_SIZE {
		err := errors.New("ciphertext too short for salt")
		return true, err
	}
	salt := ciphertext[len(ciphertext)-a.SALT_SIZE:]
	ciphertext = ciphertext[:len(ciphertext)-len(salt)]

	// decrypt data with the current secret or with one of the previous ones
	var plaintext []byte
	for _, secret := range a.decryptionSecrets(utils.OptionalArg("", tag...)) {
		var cipher *crypt_utils.AEAD
		cipher, err = a.createCipher(secret, salt)
		if err != nil {
			c.SetMessage("failed to create AEAD cipher")
			return true, err
		}
		plaintext, err = cipher.Decrypt(ciphertext, a.purpose)
		if err == nil {
			break
		}
	}
	if err != nil {
		c.SetMessage("failed to decrypt ciphertext")
		return true, err
	}

	// parse message
	err = a.Serializer.ParseMessage(plaintext, obj)
	if err != nil {
		c.SetMessage("failed to parse plaintext")
		return true, err
	}

	// done
	return true, nil
}

func GetAndDecodeBearer(sctx context.Context, enc AuthParameterEncryption, obj interface{}) (bool, error) {
	ctx := op_context.OpContext[AuthContext](sctx)
	value := GetAuthBearer(ctx)
	if value == "" {
		return false, nil
	}
	return enc.DecodeAuthParameter(sctx, AuthorizationBearer, value, obj)
}

func (a *AuthParameterEncryptionBase) Encrypt(sctx context.Context, obj interface{}) (string, error) {

	// setup
	ctx := op_context.OpContext[op_context.Context](sctx)
	c := ctx.TraceInMethod("AuthParameterEncryptionBase.Encrypt")
	var err error
	onExit := func() {
		if err != nil {
			c.SetError(err)
		}
		ctx.TraceOutMethod()
	}
	defer onExit()

	// serialize object to plaintext
	plaintext, err := a.Serializer.SerializeMessage(obj)
	if err != nil {
		c.SetMessage("failed to serialize object")
		return "", err
	}

	// generate salt
	salt, err := crypt_utils.GenerateCryptoRand(a.SALT_SIZE)
	if err != nil {
		c.SetMessage("failed to generate salt")
		return "", err
	}

	// create cipher
	cipher, err := a.createCipher(a.SECRET, salt)
	if err != nil {
		c.SetMessage("failed to create AEAD cipher")
		return "", err
	}

	// encrypt data
	ciphertext, err := cipher.Encrypt(plaintext, a.purpose)
	if err != nil {
		c.SetMessage("failed to encrypt data")
		return "", err
	}

	// append salt to ciphertext
	ciphertext = append(ciphertext, salt...)

	// encode data to string
	data := a.StringCoding.Encode(ciphertext)

	// done
	return data, nil
}

func (a *AuthParameterEncryptionBase) CurrentTag() string {
	return a.TAG
}
