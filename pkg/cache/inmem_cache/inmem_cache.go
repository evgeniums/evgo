package inmem_cache

import (
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jellydator/ttlcache/v3"
)

type InmemCache[T any] struct {
	cache *ttlcache.Cache[string, T]

	running atomic.Bool

	// counterMu makes the read and the write of Inc one step
	counterMu sync.Mutex
}

// errNotStringCache: counters are decimal strings, so only an InmemCache[string] has them.
var errNotStringCache = errors.New("counters need an in-memory cache of strings")

func New[T any]() *InmemCache[T] {
	c := &InmemCache[T]{}
	c.cache = ttlcache.New(ttlcache.WithDisableTouchOnHit[string, T]())
	return c
}

func (c *InmemCache[T]) Set(key string, value T, ttlSeconds ...int) error {

	ttl := ttlcache.NoTTL
	if len(ttlSeconds) > 0 {
		ttl = time.Second * time.Duration(ttlSeconds[0])
	}

	c.cache.Set(key, value, ttl)

	return nil
}

func (c *InmemCache[T]) Get(key string, value *T) (bool, error) {

	item := c.cache.Get(key)
	if item == nil || item.IsExpired() {
		return false, nil
	}

	*value = item.Value()
	return true, nil
}

func (c *InmemCache[T]) GetUnset(key string, value *T) (bool, error) {

	item, found := c.cache.GetAndDelete(key)
	if !found || item == nil || item.IsExpired() {
		return false, nil
	}

	*value = item.Value()
	return true, nil
}

func (c *InmemCache[T]) Unset(key string) error {

	c.cache.Delete(key)

	return nil
}

func (c *InmemCache[T]) Clear() error {

	c.cache.DeleteAll()

	return nil
}

func (c *InmemCache[T]) Touch(key string) error {

	c.cache.Touch(key)

	return nil
}

func (c *InmemCache[T]) Start() {
	c.running.Store(true)
	go c.cache.Start()
}

func (c *InmemCache[T]) Stop() {
	if c.running.Load() {
		c.cache.Stop()
	}
	c.running.Store(false)
}

func (c *InmemCache[T]) Keys() ([]string, error) {

	keys := c.cache.Keys()

	return keys, nil
}

// counter reads the counter of the key: its value and, for an item that exists, how long it still lives (NoTTL for none).
func (c *InmemCache[T]) counter(key string) (int64, time.Duration, bool, error) {

	item := c.cache.Get(key)
	if item == nil || item.IsExpired() {
		return 0, 0, false, nil
	}
	ttl := ttlcache.NoTTL
	if !item.ExpiresAt().IsZero() {
		ttl = time.Until(item.ExpiresAt())
		if ttl <= 0 {
			return 0, 0, false, nil
		}
	}
	str, ok := any(item.Value()).(string)
	if !ok {
		return 0, 0, false, errNotStringCache
	}
	n, err := strconv.ParseInt(str, 10, 64)
	if err != nil {
		return 0, 0, false, err
	}
	return n, ttl, true, nil
}

// Inc is Counter.Inc of the cache package. Concurrent Incs of the cache are serialized; a Set of a counter key is not.
func (c *InmemCache[T]) Inc(key string, ttlSeconds int) (int64, error) {

	c.counterMu.Lock()
	defer c.counterMu.Unlock()

	n, ttl, found, err := c.counter(key)
	if err != nil {
		return 0, err
	}
	if !found {
		ttl = ttlcache.NoTTL
		if ttlSeconds > 0 {
			ttl = time.Second * time.Duration(ttlSeconds)
		}
	}
	n++
	value, ok := any(strconv.FormatInt(n, 10)).(T)
	if !ok {
		return 0, errNotStringCache
	}
	c.cache.Set(key, value, ttl)
	return n, nil
}

// Count is Counter.Count of the cache package.
func (c *InmemCache[T]) Count(key string) (int64, error) {
	n, _, _, err := c.counter(key)
	return n, err
}
