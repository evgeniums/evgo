package auth_login_phash

import (
	"testing"

	"github.com/evgeniums/evgo/pkg/auth"
	"github.com/stretchr/testify/assert"
)

// The key of fake salts is the configured one, else that of the source, else the one made at start.
func TestFakeSaltKey(t *testing.T) {

	encryption := &auth.AuthParameterEncryptionBase{}
	encryption.SECRET = "test-secret-0123456789"

	handler := func(configured string) *LoginHandler {
		l := &LoginHandler{fakeSaltKey: []byte("made at start")}
		if configured != "" {
			l.FAKE_SALT_SECRET = configured
			l.fakeSaltKey = []byte(configured)
		}
		return l
	}
	derived := func(l *LoginHandler) *LoginHandler {
		l.SetFakeSaltSource(func() []byte { return encryption.DeriveKey(FakeSaltPurpose) })
		return l
	}

	// derived: another server with the same secret answers the same salt
	other := handler("")
	other.fakeSaltKey = []byte("made at another start")
	assert.Equal(t, derived(handler("")).fakeSalt("login"), derived(other).fakeSalt("login"))
	assert.NotEqual(t, handler("").fakeSalt("login"), derived(handler("")).fakeSalt("login"))

	// configured wins
	assert.Equal(t, handler("configured").fakeSalt("login"), derived(handler("configured")).fakeSalt("login"))

	assert.NotEqual(t, encryption.DeriveKey(FakeSaltPurpose), encryption.DeriveKey("another purpose"))
	assert.Len(t, encryption.DeriveKey(FakeSaltPurpose), 32)
}
