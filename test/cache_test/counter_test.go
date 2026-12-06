package cache_test

import (
	"fmt"
	"net"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/evgeniums/evgo/pkg/cache"
	"github.com/evgeniums/evgo/pkg/cache/inmem_cache"
	"github.com/evgeniums/evgo/pkg/cache/redis_cache"
	"github.com/evgeniums/evgo/pkg/logger/logger_logrus"
	"github.com/evgeniums/evgo/pkg/pubsub/pubsub_providers/pubsub_redis"
	"github.com/stretchr/testify/require"
)

// The counters of the cache (cache.Counter), checked the same way on each backend, through the cache the application
// uses (cache.New over the backend).

func inmemCache(t *testing.T) cache.Cache {
	backend := inmem_cache.New[string]()
	backend.Start()
	t.Cleanup(backend.Stop)
	return cache.New(backend)
}

// redisCache starts a redis-server of its own on a free port, or skips when there is none on the PATH.
func redisCache(t *testing.T) cache.Cache {
	bin, err := exec.LookPath("redis-server")
	if err != nil {
		t.Skip("no redis-server on the PATH")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())

	server := exec.Command(bin, "--port", fmt.Sprint(port), "--bind", "127.0.0.1", "--save", "", "--appendonly", "no")
	require.NoError(t, server.Start())
	t.Cleanup(func() {
		_ = server.Process.Kill()
		_ = server.Wait()
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			_ = conn.Close()
			break
		}
		require.True(t, time.Now().Before(deadline), "redis-server did not start")
		time.Sleep(20 * time.Millisecond)
	}

	backend := redis_cache.NewCache()
	require.NoError(t, backend.InitWithConfig(logger_logrus.New(), &pubsub_redis.RedisConfig{Host: "127.0.0.1", Port: uint16(port)}))
	t.Cleanup(backend.Stop)
	return cache.New(backend)
}

func eachBackend(t *testing.T, run func(t *testing.T, c cache.Cache)) {
	t.Run("inmem", func(t *testing.T) { run(t, inmemCache(t)) })
	t.Run("redis", func(t *testing.T) { run(t, redisCache(t)) })
}

func TestCounterCounts(t *testing.T) {
	eachBackend(t, func(t *testing.T, c cache.Cache) {
		n, err := c.Count("a")
		require.NoError(t, err)
		require.Zero(t, n)

		for want := int64(1); want <= 3; want++ {
			n, err = c.Inc("a", 60)
			require.NoError(t, err)
			require.Equal(t, want, n)
		}
		n, err = c.Count("a")
		require.NoError(t, err)
		require.Equal(t, int64(3), n)

		// keys count apart
		n, err = c.Inc("b", 60)
		require.NoError(t, err)
		require.Equal(t, int64(1), n)

		// Unset ends a counter
		require.NoError(t, c.Unset("a"))
		n, err = c.Count("a")
		require.NoError(t, err)
		require.Zero(t, n)
	})
}

// TestCounterWindowIsFixed: the expiry is set by the first Inc and a later Inc does not move it; after it the counter
// starts again.
func TestCounterWindowIsFixed(t *testing.T) {
	eachBackend(t, func(t *testing.T, c cache.Cache) {
		_, err := c.Inc("w", 2)
		require.NoError(t, err)
		time.Sleep(1200 * time.Millisecond)
		n, err := c.Inc("w", 2)
		require.NoError(t, err)
		require.Equal(t, int64(2), n)

		// past two seconds from the first Inc, though only one from the second
		time.Sleep(1100 * time.Millisecond)
		n, err = c.Count("w")
		require.NoError(t, err)
		require.Zero(t, n, "the second Inc moved the expiry")
		n, err = c.Inc("w", 2)
		require.NoError(t, err)
		require.Equal(t, int64(1), n)
	})
}

// TestCounterWithoutExpiry: a zero ttl never expires.
func TestCounterWithoutExpiry(t *testing.T) {
	eachBackend(t, func(t *testing.T, c cache.Cache) {
		_, err := c.Inc("forever", 0)
		require.NoError(t, err)
		time.Sleep(1100 * time.Millisecond)
		n, err := c.Inc("forever", 1)
		require.NoError(t, err)
		require.Equal(t, int64(2), n)
		time.Sleep(1100 * time.Millisecond)
		n, err = c.Count("forever")
		require.NoError(t, err)
		require.Equal(t, int64(2), n, "a later Inc gave the counter an expiry")
	})
}

// TestCounterLosesNoIncrement: many Incs at once all count, and each returns a different value.
func TestCounterLosesNoIncrement(t *testing.T) {
	eachBackend(t, func(t *testing.T, c cache.Cache) {
		const workers, each = 50, 40
		var wg sync.WaitGroup
		seen := make(chan int64, workers*each)
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < each; i++ {
					n, err := c.Inc("race", 60)
					if err != nil {
						t.Error(err)
						return
					}
					seen <- n
				}
			}()
		}
		wg.Wait()
		close(seen)

		n, err := c.Count("race")
		require.NoError(t, err)
		require.Equal(t, int64(workers*each), n)
		values := map[int64]bool{}
		for v := range seen {
			require.False(t, values[v], "two Incs returned %d", v)
			values[v] = true
		}
		require.Len(t, values, workers*each)
	})
}

// TestCounterNeedsAStringBackend: an in-memory cache of another type has no counters.
func TestCounterNeedsAStringBackend(t *testing.T) {
	backend := inmem_cache.New[int]()
	_, err := backend.Inc("x", 1)
	require.Error(t, err)
	_, err = cache.New(&noCounter{}).Inc("x", 1)
	require.ErrorIs(t, err, cache.ErrNoCounter)
}

// noCounter is a string backend without counters.
type noCounter struct {
	cache.StringCache
}
