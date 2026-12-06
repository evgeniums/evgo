package redis_cache

import (
	"time"

	"github.com/evgeniums/evgo/pkg/pubsub/pubsub_providers/pubsub_redis"
	"github.com/redis/go-redis/v9"
)

const RedisCacheConfigPath = "redis_cache"

type RedisCache struct {
	pubsub_redis.RedisClient
}

func NewCache() *RedisCache {
	r := &RedisCache{}
	return r
}

func (r *RedisCache) Set(key string, value string, ttlSeconds ...int) error {

	var err error

	if len(ttlSeconds) > 0 {
		ttl := time.Second * time.Duration(ttlSeconds[0])
		r.NativeHandler().SetEx(r.Context(), key, value, ttl).Err()
	} else {
		r.NativeHandler().Set(r.Context(), key, value, 0).Err()
	}

	if err != nil {
		return err
	}

	return nil
}

func (r *RedisCache) Get(key string, value *string) (bool, error) {

	var err error
	*value, err = r.NativeHandler().Get(r.Context(), key).Result()
	if err == redis.Nil {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	return true, nil
}

func (r *RedisCache) GetUnset(key string, value *string) (bool, error) {

	var err error
	*value, err = r.NativeHandler().GetDel(r.Context(), key).Result()
	if err == redis.Nil {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	return true, nil
}

func (r *RedisCache) Unset(key string) error {
	return r.NativeHandler().Del(r.Context(), key).Err()
}

func (r *RedisCache) Clear() error {
	return r.NativeHandler().FlushAll(r.Context()).Err()
}

func (r *RedisCache) Touch(key string) error {
	return r.NativeHandler().Touch(r.Context(), key).Err()
}

func (r *RedisCache) Start() {
}

func (r *RedisCache) Stop() {
	r.Shutdown(r.Context())
}

func (r *RedisCache) Keys() ([]string, error) {

	keys, err := r.NativeHandler().Keys(r.Context(), "*").Result()
	if err != nil {
		return nil, err
	}

	return keys, nil
}

// incScript adds one and sets the expiry only on the first add, in one step on the server.
var incScript = redis.NewScript(`
local n = redis.call('INCR', KEYS[1])
if n == 1 and tonumber(ARGV[1]) > 0 then
	redis.call('EXPIRE', KEYS[1], ARGV[1])
end
return n
`)

// Inc is Counter.Inc of the cache package: INCR and, on the first, EXPIRE, run as one script, so it is atomic across
// the servers that share the Redis.
func (r *RedisCache) Inc(key string, ttlSeconds int) (int64, error) {
	return incScript.Run(r.Context(), r.NativeHandler(), []string{key}, ttlSeconds).Int64()
}

// Count is Counter.Count of the cache package.
func (r *RedisCache) Count(key string) (int64, error) {
	n, err := r.NativeHandler().Get(r.Context(), key).Int64()
	if err == redis.Nil {
		return 0, nil
	}
	return n, err
}
