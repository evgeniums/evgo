package auth_login_phash

import (
	"encoding/hex"
	"testing"

	"github.com/evgeniums/evgo/pkg/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fromHex(t *testing.T, s string) []byte {
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	return b
}

func sequence(from byte, length int) []byte {
	b := make([]byte, length)
	for i := range b {
		b[i] = from + byte(i)
	}
	return b
}

// The values are those of doc/signin-protocol.md of the application, which clients are written against. Change them
// only with a new protocol version.
func TestHss2Vectors(t *testing.T) {

	secret := "correct horse battery staple"
	salt := "Xb2kPq9rTzAm4Cde"

	k := fromHex(t, "bad5eb4c5f8ce574ce0d7c09e42e8fa732129226de16eeb76f270b75938c76ff")
	assert.Equal(t, utils.Base64Encode(k), PasswordHash(secret, salt), "K is what v1 stores and sends")

	assert.Equal(t, fromHex(t, "e2844ef4b57009bce94585250a5d33fd3eaf305066c9fc8647d55de93b93b48f"), ScramClientKey(k))
	keys := DeriveScramKeys(k)
	assert.Equal(t, fromHex(t, "9acf3f343a34b670079b287b47adfae33d50ab92f4b3c41b40dbe1b68b8109a1"), keys.StoredKey)
	assert.Equal(t, fromHex(t, "f82a067f950c6182a91665281d32adeee07dbd085f537f41ce14a1cdcfe01805"), keys.ServerKey)
	assert.True(t, keys.CheckK(k))
	assert.False(t, keys.CheckK(keys.StoredKey), "what is stored does not sign in")

	params := AuthParams{
		Login:       "login1",
		Topic:       "topic1",
		Salt:        salt,
		ServerNonce: sequence(0x00, 32),
		ClientNonce: sequence(0x20, 32),
		Generation:  sequence(0xa0, 16),
	}
	msg := params.AuthMessage()
	assert.Equal(t, "68737332000000066c6f67696e3100000006746f70696331000000105862326b50713972547a416d3443646500000020"+
		"000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f00000020"+
		"202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f00000010a0a1a2a3a4a5a6a7a8a9aaabacadaeaf",
		hex.EncodeToString(msg))

	proof := ClientProof(k, msg)
	assert.Equal(t, fromHex(t, "56edc94b569d15376e24a5581bf8257cf1ba98b25444af591ba371bc9271e421"), proof)
	assert.True(t, keys.CheckProof(proof, msg))

	signature := keys.ServerSignature(msg, sequence(0xb0, 16))
	assert.Equal(t, fromHex(t, "8e11e84e62d7c397efe94b0a4541fc7adc0963b83ae94311f4fce76dff11bdcf"), signature)
	assert.Equal(t, msg, params.AuthMessage(), "the signature does not change the message")

	params.Generation = nil
	assert.Equal(t, fromHex(t, "338d1bf3f5a9b8b0ca5980bf9f6c49366e4fd494a035185bcacd1dfcd324f37a"),
		ClientProof(k, params.AuthMessage()))
}

func TestProofIsBoundToTheSignIn(t *testing.T) {

	k := sequence(0x01, 32)
	keys := DeriveScramKeys(k)
	params := AuthParams{Login: "login1", Topic: "topic1", Salt: "salt", ServerNonce: sequence(0, 32), ClientNonce: sequence(32, 32)}
	proof := ClientProof(k, params.AuthMessage())
	require.True(t, keys.CheckProof(proof, params.AuthMessage()))

	for name, change := range map[string]func(p *AuthParams){
		"login":        func(p *AuthParams) { p.Login = "login2" },
		"topic":        func(p *AuthParams) { p.Topic = "topic2" },
		"salt":         func(p *AuthParams) { p.Salt = "other" },
		"server nonce": func(p *AuthParams) { p.ServerNonce = sequence(1, 32) },
		"client nonce": func(p *AuthParams) { p.ClientNonce = sequence(33, 32) },
		"generation":   func(p *AuthParams) { p.Generation = sequence(0, 16) },
		// the same bytes split into the fields in another way
		"field borders": func(p *AuthParams) { p.Login, p.Topic = "login1t", "opic1" },
	} {
		changed := params
		change(&changed)
		assert.False(t, keys.CheckProof(proof, changed.AuthMessage()), name)
	}

	assert.False(t, DeriveScramKeys(sequence(0x02, 32)).CheckProof(proof, params.AuthMessage()), "another secret")
	assert.False(t, keys.CheckProof(proof[:16], params.AuthMessage()), "short proof")
	assert.False(t, keys.CheckProof(nil, params.AuthMessage()), "no proof")
}
