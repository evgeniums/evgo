package cache

import (
	"errors"

	"github.com/evgeniums/evgo/pkg/message"
	"github.com/evgeniums/evgo/pkg/message/message_json"
	"github.com/evgeniums/evgo/pkg/utils"
)

// Counter is an integer per key that a cache adds to atomically, for limits counted across concurrent calls and, with
// a shared backend such as Redis, across servers. A counter key holds a plain decimal number, not a serialized object:
// it is read with Count, never with Get, and is not written with Set.
type Counter interface {
	// Inc adds one to the counter of the key and returns the new value. A key that does not exist, or has expired,
	// starts at one and expires ttlSeconds later (never when ttlSeconds is zero). A later Inc does not move the expiry,
	// so a counter covers a fixed window from its first Inc.
	Inc(key string, ttlSeconds int) (int64, error)

	// Count returns the counter of the key, zero when it does not exist or has expired.
	Count(key string) (int64, error)
}

// ErrNoCounter is the error of Inc and Count on a cache whose backend has no atomic counter.
var ErrNoCounter = errors.New("the cache backend has no atomic counter")

type Cache interface {
	Set(key string, value interface{}, ttlSeconds ...int) error
	Get(key string, value interface{}) (bool, error)
	Unset(key string) error
	GetUnset(key string, value interface{}) (bool, error)
	Touch(key string) error
	Keys() ([]string, error)
	Clear() error
	Counter
}

type GenericCache[T any] interface {
	Set(key string, value T, ttlSeconds ...int) error
	Get(key string, value *T) (bool, error)
	Unset(key string) error
	GetUnset(key string, value *T) (bool, error)
	Touch(key string) error
	Keys() ([]string, error)
	Clear() error
}

type StringCache = GenericCache[string]

type SerializedObjectCache struct {
	impl         StringCache
	Serializer   message.Serializer
	StringCoding utils.StringCoding
}

func New(backend StringCache, serializer ...message.Serializer) *SerializedObjectCache {
	c := &SerializedObjectCache{}
	c.impl = backend
	c.Serializer = utils.OptionalArg[message.Serializer](&message_json.JsonSerializer{}, serializer...)
	c.StringCoding = &utils.Base64StringCoding{}
	return c
}

func (c *SerializedObjectCache) Set(key string, value interface{}, ttlSeconds ...int) error {

	b, err := c.Serializer.SerializeMessage(value)
	if err != nil {
		return err
	}
	str := c.StringCoding.Encode(b)

	return c.impl.Set(key, str, ttlSeconds...)
}

func (c *SerializedObjectCache) Get(key string, obj interface{}) (bool, error) {

	var val string

	found, err := c.impl.Get(key, &val)
	if !found || err != nil {
		return false, err
	}

	b, err := c.StringCoding.Decode(val)
	if err != nil {
		return true, err
	}

	err = c.Serializer.ParseMessage(b, obj)
	if err != nil {
		return true, err
	}

	return true, nil
}

func (c *SerializedObjectCache) GetUnset(key string, obj interface{}) (bool, error) {

	var val string

	found, err := c.impl.GetUnset(key, &val)
	if !found || err != nil {
		return false, err
	}

	b, err := c.StringCoding.Decode(val)
	if err != nil {
		return true, err
	}

	err = c.Serializer.ParseMessage(b, obj)
	if err != nil {
		return true, err
	}

	return true, nil
}

func (c *SerializedObjectCache) Unset(key string) error {
	return c.impl.Unset(key)
}

func (c *SerializedObjectCache) Clear() error {
	return c.impl.Clear()
}

func (c *SerializedObjectCache) Touch(key string) error {
	return c.impl.Touch(key)
}

func (c *SerializedObjectCache) Keys() ([]string, error) {
	return c.impl.Keys()
}

// Inc is the backend's Counter.Inc; the counter is stored as the backend's plain value, unserialized.
func (c *SerializedObjectCache) Inc(key string, ttlSeconds int) (int64, error) {
	counter, ok := c.impl.(Counter)
	if !ok {
		return 0, ErrNoCounter
	}
	return counter.Inc(key, ttlSeconds)
}

// Count is the backend's Counter.Count.
func (c *SerializedObjectCache) Count(key string) (int64, error) {
	counter, ok := c.impl.(Counter)
	if !ok {
		return 0, ErrNoCounter
	}
	return counter.Count(key)
}
