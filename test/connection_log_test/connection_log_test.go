package connection_log_test

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/evgeniums/evgo/pkg/app_context"
	"github.com/evgeniums/evgo/pkg/connection_log"
	"github.com/evgeniums/evgo/pkg/test_utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var _, testBasePath, _, _ = runtime.Caller(0)
var testDir = filepath.Dir(testBasePath)

func initApp(t *testing.T) (app_context.Context, context.Context) {
	return test_utils.InitAppContext(t, testDir, connection_log.DbModels(), "connection_log.jsonc")
}

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *clock {
	return &clock{now: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// memStorage keeps the last stored state of each record.
type memStorage struct {
	connection_log.NoneStorage
	mu      sync.Mutex
	records map[string]connection_log.Record
	opens   int
	updates int
	fail    bool
}

func newMemStorage() *memStorage {
	return &memStorage{records: map[string]connection_log.Record{}}
}

func (m *memStorage) Open(_ context.Context, r *connection_log.Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail {
		return errors.New("storage is down")
	}
	m.opens++
	m.records[r.ID] = *r
	return nil
}

func (m *memStorage) Update(_ context.Context, records []*connection_log.Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail {
		return errors.New("storage is down")
	}
	for _, r := range records {
		m.updates++
		m.records[r.ID] = *r
	}
	return nil
}

func (m *memStorage) list() []connection_log.Record {
	m.mu.Lock()
	defer m.mu.Unlock()
	res := make([]connection_log.Record, 0, len(m.records))
	for _, r := range m.records {
		res = append(res, r)
	}
	sort.Slice(res, func(i, j int) bool { return res[i].ID < res[j].ID })
	return res
}

func (m *memStorage) setFail(fail bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fail = fail
}

type fixture struct {
	app     app_context.Context
	tracker *connection_log.TrackerBase
	storage *memStorage
	clock   *clock
}

func newFixture(t *testing.T, configPath string) *fixture {
	app, _ := initApp(t)
	t.Cleanup(app.Close)
	f := &fixture{app: app, storage: newMemStorage(), clock: newClock()}
	tracker, err := connection_log.New(app, configPath, connection_log.Options{Now: f.clock.Now, Storage: f.storage})
	require.NoError(t, err)
	f.tracker = tracker
	return f
}

// advance moves the clock and runs a tick.
func (f *fixture) advance(d time.Duration) {
	f.clock.Advance(d)
	f.tracker.Step()
}

func key(login string, ip string) connection_log.Key {
	return connection_log.Key{User: "user1", Login: login, Ip: ip, UserAgent: "agent", Kind: "operational"}
}

var device = map[string]string{"name": "phone", "platform": "ios"}

func TestStreamsInsideTheWindowAreOneRecord(t *testing.T) {
	f := newFixture(t, "tracker")

	h := f.tracker.StreamOpened(key("login1", "10.0.0.1"), device)
	f.tracker.Step()
	require.Len(t, f.storage.list(), 1)
	r := f.storage.list()[0]
	assert.Equal(t, "node1", r.InstanceId)
	assert.Equal(t, "phone", r.Device["name"])
	assert.Nil(t, r.EndedAt)
	assert.Equal(t, 1, r.Streams)

	f.clock.Advance(time.Minute)
	f.tracker.StreamClosed(h, connection_log.EndClosed)
	f.advance(299 * time.Second)

	h = f.tracker.StreamOpened(key("login1", "10.0.0.1"), device)
	f.clock.Advance(time.Minute)
	f.tracker.StreamClosed(h, connection_log.EndClosed)
	closedAt := f.clock.Now()
	f.advance(301 * time.Second)

	records := f.storage.list()
	require.Len(t, records, 1)
	r = records[0]
	assert.Equal(t, 2, r.Streams)
	assert.Equal(t, 1, r.Reconnects)
	assert.Equal(t, connection_log.EndClosed, r.EndReason)
	require.NotNil(t, r.EndedAt)
	assert.Equal(t, closedAt, *r.EndedAt)
}

func TestAStreamAfterTheWindowIsANewRecord(t *testing.T) {
	f := newFixture(t, "tracker")

	h := f.tracker.StreamOpened(key("login1", "10.0.0.1"), nil)
	f.tracker.StreamClosed(h, connection_log.EndClosed)
	// no tick in between: the window is checked when the stream comes
	f.clock.Advance(300 * time.Second)
	f.tracker.StreamOpened(key("login1", "10.0.0.1"), nil)
	f.tracker.Step()

	records := f.storage.list()
	require.Len(t, records, 2)
	assert.Equal(t, connection_log.EndClosed, records[0].EndReason)
	assert.Nil(t, records[1].EndedAt)
	assert.Zero(t, records[1].Reconnects)
}

func TestAnotherStreamKeepsTheRecordOpen(t *testing.T) {
	f := newFixture(t, "tracker")

	first := f.tracker.StreamOpened(key("login1", "10.0.0.1"), nil)
	f.tracker.StreamOpened(key("login1", "10.0.0.1"), nil)
	f.tracker.StreamClosed(first, connection_log.EndClosed)
	// closing the same stream again changes nothing
	f.tracker.StreamClosed(first, connection_log.EndClosed)
	f.advance(time.Hour)

	records := f.storage.list()
	require.Len(t, records, 1)
	assert.Nil(t, records[0].EndedAt)
	assert.Equal(t, 2, records[0].Streams)
	assert.Zero(t, records[0].Reconnects)
}

func TestRequestsOnlyEndWhenIdle(t *testing.T) {
	f := newFixture(t, "tracker")

	f.tracker.Request(key("login1", "10.0.0.1"), device)
	f.clock.Advance(150 * time.Second)
	f.tracker.Request(key("login1", "10.0.0.1"), device)
	last := f.clock.Now()
	f.advance(199 * time.Second)
	require.Len(t, f.storage.list(), 1)
	assert.Nil(t, f.storage.list()[0].EndedAt)

	f.advance(time.Second)
	r := f.storage.list()[0]
	assert.Equal(t, connection_log.EndIdle, r.EndReason)
	require.NotNil(t, r.EndedAt)
	assert.Equal(t, last, *r.EndedAt)
	assert.Equal(t, 2, r.Requests)
	assert.Zero(t, r.Streams)
}

func TestACutOffEndsAtOnce(t *testing.T) {
	f := newFixture(t, "tracker")

	first := f.tracker.StreamOpened(key("login1", "10.0.0.1"), nil)
	second := f.tracker.StreamOpened(key("login1", "10.0.0.1"), nil)
	f.tracker.Step()
	f.clock.Advance(time.Second)
	f.tracker.StreamClosed(first, connection_log.EndCutOff)
	f.tracker.StreamClosed(second, connection_log.EndCutOff)
	f.tracker.Step()

	records := f.storage.list()
	require.Len(t, records, 1)
	assert.Equal(t, connection_log.EndCutOff, records[0].EndReason)
	require.NotNil(t, records[0].EndedAt)
	assert.Equal(t, f.clock.Now(), *records[0].EndedAt)
}

func TestTheLastActivityIsStoredOncePerPeriod(t *testing.T) {
	f := newFixture(t, "tracker")

	f.tracker.StreamOpened(key("login1", "10.0.0.1"), nil)
	f.tracker.Step()
	assert.Zero(t, f.storage.updates)

	f.advance(99 * time.Second)
	assert.Zero(t, f.storage.updates)

	f.advance(time.Second)
	assert.Equal(t, 1, f.storage.updates)
	assert.Equal(t, f.clock.Now(), f.storage.list()[0].LastActiveAt)

	f.advance(30 * time.Second)
	assert.Equal(t, 1, f.storage.updates)
}

func TestAFailedWriteIsRetried(t *testing.T) {
	f := newFixture(t, "tracker")
	f.storage.setFail(true)

	h := f.tracker.StreamOpened(key("login1", "10.0.0.1"), nil)
	f.tracker.Step()
	assert.Empty(t, f.storage.list())
	f.tracker.StreamClosed(h, connection_log.EndCutOff)
	f.tracker.Step()

	f.storage.setFail(false)
	f.tracker.Step()
	records := f.storage.list()
	require.Len(t, records, 1)
	assert.Equal(t, connection_log.EndCutOff, records[0].EndReason)
	assert.Equal(t, 1, f.storage.opens)
}

func TestShutdownEndsEverything(t *testing.T) {
	f := newFixture(t, "tracker")

	f.tracker.StreamOpened(key("login1", "10.0.0.1"), nil)
	closed := f.tracker.StreamOpened(key("login2", "10.0.0.2"), nil)
	f.tracker.StreamClosed(closed, connection_log.EndClosed)
	f.tracker.Request(key("login3", "10.0.0.3"), nil)
	f.clock.Advance(time.Minute)

	require.NoError(t, f.tracker.Shutdown(context.Background()))
	require.NoError(t, f.tracker.Shutdown(context.Background()))
	f.tracker.Request(key("login4", "10.0.0.4"), nil)
	assert.Nil(t, f.tracker.StreamOpened(key("login5", "10.0.0.5"), nil))
	f.tracker.Step()

	reasons := map[string]string{}
	for _, r := range f.storage.list() {
		require.NotNil(t, r.EndedAt, r.Login)
		reasons[r.Login] = r.EndReason
	}
	assert.Equal(t, map[string]string{
		"login1": connection_log.EndShutdown,
		"login2": connection_log.EndClosed,
		"login3": connection_log.EndShutdown,
	}, reasons)
}

func TestConnectionsOverTheLimitAreDropped(t *testing.T) {
	f := newFixture(t, "small")

	f.tracker.Request(key("login1", "10.0.0.1"), nil)
	f.tracker.Request(key("login2", "10.0.0.1"), nil)
	assert.Nil(t, f.tracker.StreamOpened(key("login3", "10.0.0.1"), nil))
	// a nil handle is ignored
	f.tracker.StreamClosed(nil, connection_log.EndClosed)
	// the ones that are held still count
	f.tracker.Request(key("login1", "10.0.0.1"), nil)
	f.tracker.Step()

	assert.Equal(t, 1, f.tracker.Dropped())
	assert.Len(t, f.storage.list(), 2)
}

func TestTwoPlacesAtOnceAreFlagged(t *testing.T) {
	f := newFixture(t, "tracker")

	f.tracker.StreamOpened(key("login1", "10.0.0.1"), nil)
	f.tracker.StreamOpened(key("login1", "10.0.0.2"), nil)
	f.tracker.StreamOpened(key("login2", "10.0.0.3"), nil)
	f.advance(599 * time.Second)
	for _, r := range f.storage.list() {
		assert.Empty(t, r.Flags)
	}

	f.advance(time.Second)
	flags := map[string]string{}
	for _, r := range f.storage.list() {
		flags[r.Ip] = r.Flags
	}
	assert.Equal(t, map[string]string{
		"10.0.0.1": connection_log.FlagConcurrent,
		"10.0.0.2": connection_log.FlagConcurrent,
		"10.0.0.3": "",
	}, flags)
}

func TestAMoveToAnotherAddressIsNotFlagged(t *testing.T) {
	f := newFixture(t, "tracker")

	h := f.tracker.StreamOpened(key("login1", "10.0.0.1"), nil)
	f.clock.Advance(time.Hour)
	f.tracker.StreamClosed(h, connection_log.EndClosed)
	f.tracker.StreamOpened(key("login1", "10.0.0.2"), nil)
	// the first one still waits for a reconnect while the second one lives
	f.advance(299 * time.Second)

	for _, r := range f.storage.list() {
		assert.Empty(t, r.Flags)
	}
}

func TestWithoutConfigurationNothingIsStored(t *testing.T) {
	app, sctx := initApp(t)
	defer app.Close()

	tracker, err := connection_log.New(app, "absent")
	require.NoError(t, err)
	assert.Equal(t, connection_log.StorageNone, tracker.STORAGE)
	assert.NotEmpty(t, tracker.InstanceId())

	tracker.Request(key("login1", "10.0.0.1"), nil)
	tracker.Step()
	require.NoError(t, tracker.Shutdown(context.Background()))

	records, _, err := connection_log.NewDbStorage(app).List(sctx, connection_log.Filter{})
	require.NoError(t, err)
	assert.Empty(t, records)
}

func TestDbStorage(t *testing.T) {
	app, sctx := initApp(t)
	defer app.Close()
	c := newClock()
	tracker, err := connection_log.New(app, "dblog", connection_log.Options{Now: c.Now})
	require.NoError(t, err)
	storage := connection_log.NewDbStorage(app)

	tracker.StreamOpened(key("login1", "10.0.0.1"), device)
	tracker.Step()
	time.Sleep(2 * time.Millisecond) // ids are ordered by their millisecond
	closed := tracker.StreamOpened(key("login2", "10.0.0.2"), nil)
	time.Sleep(2 * time.Millisecond)
	tracker.Request(key("login3", "10.0.0.3"), nil)
	tracker.Step()
	c.Advance(time.Minute)
	tracker.StreamClosed(closed, connection_log.EndCutOff)
	c.Advance(time.Minute)
	tracker.Step()

	all, next, err := storage.List(sctx, connection_log.Filter{})
	require.NoError(t, err)
	assert.Empty(t, next)
	require.Len(t, all, 3)
	assert.Equal(t, []string{"login3", "login2", "login1"}, []string{all[0].Login, all[1].Login, all[2].Login})
	assert.Equal(t, device, all[2].Device)
	assert.Equal(t, "user1", all[2].User)
	assert.Equal(t, connection_log.EndCutOff, all[1].EndReason)
	require.NotNil(t, all[1].EndedAt)
	assert.True(t, all[1].EndedAt.Equal(c.Now().Add(-time.Minute)))
	assert.True(t, all[2].LastActiveAt.Equal(c.Now()), "an update of an open record is stored")
	assert.Nil(t, all[2].EndedAt)

	// pages
	page, next, err := storage.List(sctx, connection_log.Filter{Limit: 2})
	require.NoError(t, err)
	require.Len(t, page, 2)
	require.NotEmpty(t, next)
	page, next, err = storage.List(sctx, connection_log.Filter{Limit: 2, After: next})
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, "login1", page[0].Login)
	assert.Empty(t, next)

	// selections
	page, _, err = storage.List(sctx, connection_log.Filter{Login: "login2", User: "user1", Ip: "10.0.0.2"})
	require.NoError(t, err)
	require.Len(t, page, 1)
	page, _, err = storage.List(sctx, connection_log.Filter{Since: c.Now()})
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, "login1", page[0].Login)

	// another process is gone: its open records end, the ones of the excluded instance do not
	require.NoError(t, storage.CloseStale(sctx, c.Now().Add(time.Second), "node1"))
	page, _, err = storage.List(sctx, connection_log.Filter{Login: "login1"})
	require.NoError(t, err)
	assert.Nil(t, page[0].EndedAt)
	require.NoError(t, storage.CloseStale(sctx, c.Now(), "node2"))
	page, _, err = storage.List(sctx, connection_log.Filter{Login: "login1"})
	require.NoError(t, err)
	assert.Nil(t, page[0].EndedAt, "a record active at the time is not stale")

	// a restart with the same instance id ends what was left open, at the last activity
	restarted, err := connection_log.New(app, "dblog", connection_log.Options{Now: c.Now})
	require.NoError(t, err)
	restarted.Recover()
	page, _, err = storage.List(sctx, connection_log.Filter{Login: "login1"})
	require.NoError(t, err)
	require.NotNil(t, page[0].EndedAt)
	assert.True(t, page[0].EndedAt.Equal(page[0].LastActiveAt))
	assert.Equal(t, connection_log.EndCrashed, page[0].EndReason)
	page, _, err = storage.List(sctx, connection_log.Filter{Login: "login2"})
	require.NoError(t, err)
	assert.Equal(t, connection_log.EndCutOff, page[0].EndReason, "an ended record stays as it was")

	// old records are removed
	removed, err := storage.Purge(sctx, c.Now().Add(-90*time.Second))
	require.NoError(t, err)
	assert.Equal(t, 1, removed)
	all, _, err = storage.List(sctx, connection_log.Filter{})
	require.NoError(t, err)
	assert.Len(t, all, 2)
}

func TestPurgeRemovesMoreThanOneBatch(t *testing.T) {
	app, sctx := initApp(t)
	defer app.Close()
	storage := connection_log.NewDbStorage(app)

	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 1100; i++ {
		require.NoError(t, storage.Open(sctx, &connection_log.Record{ID: string(rune('a'+i/100)) + string(rune('a'+i%100)), LastActiveAt: old}))
	}
	removed, err := storage.Purge(sctx, old.Add(time.Hour))
	require.NoError(t, err)
	assert.Equal(t, 1100, removed)
}

func TestRunStoresAndShutsDown(t *testing.T) {
	app, sctx := initApp(t)
	defer app.Close()
	tracker, err := connection_log.New(app, "dblog")
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer close(done)
		tracker.Run(context.Background())
	}()

	tracker.StreamOpened(key("login1", "10.0.0.1"), nil)
	storage := connection_log.NewDbStorage(app)
	// a new record is stored without waiting for a tick
	require.Eventually(t, func() bool {
		records, _, err := storage.List(sctx, connection_log.Filter{})
		return err == nil && len(records) == 1
	}, 5*time.Second, 20*time.Millisecond)

	require.NoError(t, tracker.Shutdown(context.Background()))
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
	records, _, err := storage.List(sctx, connection_log.Filter{})
	require.NoError(t, err)
	assert.Equal(t, connection_log.EndShutdown, records[0].EndReason)
}

func TestARefusedAttemptIsARecordOfItsOwn(t *testing.T) {
	f := newFixture(t, "tracker")

	f.tracker.StreamOpened(key("login1", "10.0.0.1"), device)
	f.tracker.Step()
	// the same key as the live record, as a copy behind the same address would have
	f.tracker.Refused(key("login1", "10.0.0.1"), device, "cloned")
	f.tracker.Refused(key("login1", "10.0.0.1"), device, "cloned")
	f.tracker.Request(key("login1", "10.0.0.1"), device)
	f.tracker.Step()

	records := f.storage.list()
	require.Len(t, records, 3)
	assert.Nil(t, records[0].EndedAt, "the live record is not ended by a refusal")
	for _, r := range records[1:] {
		require.NotNil(t, r.EndedAt)
		assert.Equal(t, r.StartedAt, *r.EndedAt)
		assert.Equal(t, "cloned", r.EndReason)
		assert.Equal(t, 1, r.Requests)
		assert.Zero(t, r.Streams)
		assert.Equal(t, device, r.Device)
	}
}
