package connection_log

import (
	"context"
	"encoding/hex"
	"maps"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/evgeniums/evgo/pkg/app_context"
	"github.com/evgeniums/evgo/pkg/config/object_config"
	"github.com/evgeniums/evgo/pkg/crypt_utils"
	"github.com/evgeniums/evgo/pkg/logger"
	"github.com/evgeniums/evgo/pkg/utils"
)

const (
	updateBatch = 200

	// the user agent is whatever the client sends: it is cut to this length
	maxUserAgent = 256
)

func trimKey(key Key) Key {
	if len(key.UserAgent) > maxUserAgent {
		key.UserAgent = strings.ToValidUTF8(key.UserAgent[:maxUserAgent], "")
	}
	return key
}

type entry struct {
	record Record
	// open is how many streams of the key are open now.
	open      int
	hadStream bool
	// closeReason is why the last stream was closed, while no stream is open.
	closeReason string
	ended       bool
	// stored tells that the record was opened in the storage.
	stored bool
	// writtenAt and writtenActiveAt are when the record was last handed to the storage and with which last activity.
	writtenAt       time.Time
	writtenActiveAt time.Time
}

// Handle is one open stream of a tracker.
type Handle struct {
	entry  *entry
	closed bool
}

// Options replace parts of a tracker. They are meant for tests.
type Options struct {
	Now     func() time.Time
	Storage Storage
}

// TrackerBase is the Tracker.
type TrackerBase struct {
	TrackerConfig

	app     app_context.Context
	storage Storage
	now     func() time.Time

	// mu guards the fields below. Nothing slow is done under it.
	mu      sync.Mutex
	entries map[Key]*entry
	dirty   map[*entry]struct{}
	// finished is how many ended entries wait to be stored.
	finished int
	dropped  int
	reported int
	closed   bool

	// writeMu keeps the calls of the storage one at a time.
	writeMu sync.Mutex
	wake    chan struct{}
	stop    chan struct{}
}

func (t *TrackerBase) Config() interface{} {
	return &t.TrackerConfig
}

// New makes a tracker with the configuration at configPath. Without a configuration the storage is "none".
func New(app app_context.Context, configPath string, options ...Options) (*TrackerBase, error) {

	t := &TrackerBase{
		app:     app,
		entries: make(map[Key]*entry),
		dirty:   make(map[*entry]struct{}),
		wake:    make(chan struct{}, 1),
		stop:    make(chan struct{}),
	}
	err := object_config.LoadLogValidateApp(app, t, "connection_log", configPath)
	if err != nil {
		return nil, app.Logger().PushFatalStack("failed to load configuration of connection log", err)
	}
	if t.INSTANCE_ID == "" {
		random, err := crypt_utils.GenerateCryptoRand(8)
		if err != nil {
			return nil, app.Logger().PushFatalStack("failed to make instance id of connection log", err)
		}
		t.INSTANCE_ID = hex.EncodeToString(random)
	}

	opts := utils.OptionalArg(Options{}, options...)
	t.now = opts.Now
	if t.now == nil {
		t.now = time.Now
	}
	t.storage = opts.Storage
	if t.storage == nil {
		if t.STORAGE == StorageDb {
			t.storage = NewDbStorage(app)
		} else {
			t.storage = NoneStorage{}
		}
	}
	return t, nil
}

func (t *TrackerBase) InstanceId() string {
	return t.INSTANCE_ID
}

// Dropped is how many connections were not logged because MAX_ENTRIES were held already.
func (t *TrackerBase) Dropped() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.dropped
}

func (t *TrackerBase) time() time.Time {
	return t.now().UTC().Truncate(time.Microsecond)
}

func seconds(n int) time.Duration {
	return time.Duration(n) * time.Second
}

// window is how long an entry without open streams waits for more activity.
func (t *TrackerBase) window(e *entry) time.Duration {
	if e.hadStream {
		return seconds(t.MERGE_WINDOW_SECONDS)
	}
	return seconds(t.IDLE_TIMEOUT_SECONDS)
}

func (t *TrackerBase) expired(e *entry, now time.Time) bool {
	return e.open == 0 && now.Sub(e.record.LastActiveAt) >= t.window(e)
}

// entryFor returns the entry that an activity of the key belongs to, making one when there is none. It returns nil when
// the tracker is closed or full. The caller holds mu.
func (t *TrackerBase) entryFor(key Key, device map[string]string, now time.Time) *entry {
	if t.closed {
		return nil
	}
	key = trimKey(key)
	e := t.entries[key]
	if e != nil && t.expired(e, now) {
		t.end(e, e.closeReason, e.record.LastActiveAt)
		e = nil
	}
	if e != nil {
		return e
	}
	e = t.newEntry(key, device, now)
	if e == nil {
		return nil
	}
	t.entries[key] = e
	t.dirty[e] = struct{}{}
	t.signal()
	return e
}

// newEntry makes an entry that the caller keeps. It returns nil when the tracker is full. The caller holds mu.
func (t *TrackerBase) newEntry(key Key, device map[string]string, now time.Time) *entry {
	if len(t.entries)+t.finished >= t.MAX_ENTRIES {
		t.dropped++
		return nil
	}
	return &entry{record: Record{
		ID:           utils.GenerateID(),
		InstanceId:   t.INSTANCE_ID,
		Key:          key,
		Device:       maps.Clone(device),
		StartedAt:    now,
		LastActiveAt: now,
		CreatedAt:    now,
	}}
}

func (t *TrackerBase) Refused(key Key, device map[string]string, reason string) {
	now := t.time()

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.closed {
		return
	}
	e := t.newEntry(trimKey(key), device, now)
	if e == nil {
		return
	}
	e.record.Requests = 1
	e.record.EndedAt = &now
	e.record.EndReason = reason
	e.ended = true
	t.dirty[e] = struct{}{}
	t.finished++
	t.signal()
}

func (t *TrackerBase) StreamOpened(key Key, device map[string]string) *Handle {
	now := t.time()

	t.mu.Lock()
	defer t.mu.Unlock()

	e := t.entryFor(key, device, now)
	if e == nil {
		return nil
	}
	if e.hadStream && e.open == 0 {
		e.record.Reconnects++
	}
	e.hadStream = true
	e.closeReason = ""
	e.open++
	e.record.Streams++
	e.record.LastActiveAt = now
	return &Handle{entry: e}
}

func (t *TrackerBase) StreamClosed(handle *Handle, reason string) {
	if handle == nil {
		return
	}
	now := t.time()

	t.mu.Lock()
	defer t.mu.Unlock()

	e := handle.entry
	if t.closed || handle.closed || e.ended {
		return
	}
	handle.closed = true
	e.open--
	e.record.LastActiveAt = now
	if reason == "" {
		reason = EndClosed
	}
	if reason == EndCutOff {
		// a stopped login does not come back: the record is not kept for a reconnect
		t.end(e, EndCutOff, now)
		t.signal()
		return
	}
	if e.open == 0 {
		e.closeReason = reason
	}
}

func (t *TrackerBase) Request(key Key, device map[string]string) {
	now := t.time()

	t.mu.Lock()
	defer t.mu.Unlock()

	e := t.entryFor(key, device, now)
	if e == nil {
		return
	}
	e.record.Requests++
	e.record.LastActiveAt = now
}

// end takes the entry out and leaves its record to be stored. The caller holds mu.
func (t *TrackerBase) end(e *entry, reason string, at time.Time) {
	if reason == "" {
		reason = EndIdle
	}
	e.record.EndedAt = &at
	e.record.EndReason = reason
	e.ended = true
	delete(t.entries, e.record.Key)
	t.dirty[e] = struct{}{}
	t.finished++
}

func (t *TrackerBase) signal() {
	select {
	case t.wake <- struct{}{}:
	default:
	}
}

// tick ends the records whose time is over and marks the ones whose activity is to be stored.
func (t *TrackerBase) tick() {
	now := t.time()
	updatePeriod := seconds(t.UPDATE_PERIOD_SECONDS)

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.closed {
		return
	}
	for _, e := range t.entries {
		if e.open > 0 {
			e.record.LastActiveAt = now
		} else if t.expired(e, now) {
			t.end(e, e.closeReason, e.record.LastActiveAt)
			continue
		}
		if e.record.LastActiveAt.After(e.writtenActiveAt) && now.Sub(e.writtenAt) >= updatePeriod {
			t.dirty[e] = struct{}{}
		}
	}
	t.checkConcurrent()

	if t.dropped > t.reported {
		t.app.Logger().Warn("connection log is full, connections are not logged",
			logger.Fields{"max_entries": t.MAX_ENTRIES, "dropped": t.dropped - t.reported})
		t.reported = t.dropped
	}
}

// checkConcurrent warns of logins that are connected from two places at once for long. The caller holds mu.
func (t *TrackerBase) checkConcurrent() {
	if t.CLONE_OVERLAP_SECONDS == 0 {
		return
	}
	limit := seconds(t.CLONE_OVERLAP_SECONDS)

	type login struct{ tenancy, login, kind string }
	byLogin := make(map[login][]*entry, len(t.entries))
	for key, e := range t.entries {
		id := login{key.Tenancy, key.Login, key.Kind}
		byLogin[id] = append(byLogin[id], e)
	}
	for id, entries := range byLogin {
		if len(entries) < 2 {
			continue
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].record.ID < entries[j].record.ID })
		for i, a := range entries {
			for _, b := range entries[i+1:] {
				if a.record.Ip == b.record.Ip && a.record.UserAgent == b.record.UserAgent {
					continue
				}
				if a.record.Flags == FlagConcurrent && b.record.Flags == FlagConcurrent {
					continue
				}
				from := a.record.StartedAt
				if b.record.StartedAt.After(from) {
					from = b.record.StartedAt
				}
				to := a.record.LastActiveAt
				if b.record.LastActiveAt.Before(to) {
					to = b.record.LastActiveAt
				}
				if to.Sub(from) < limit {
					continue
				}
				for _, e := range []*entry{a, b} {
					e.record.Flags = FlagConcurrent
					t.dirty[e] = struct{}{}
				}
				t.app.Logger().Warn("login is connected from two places at the same time, its data may be copied",
					logger.Fields{"login": id.login, "user": a.record.User, "first_ip": a.record.Ip,
						"first_user_agent": a.record.UserAgent, "second_ip": b.record.Ip, "second_user_agent": b.record.UserAgent})
			}
		}
	}
}

type pending struct {
	entry  *entry
	record Record
}

// flush stores the records that changed. What fails is kept for the next time.
func (t *TrackerBase) flush(sctx context.Context) {
	t.writeMu.Lock()
	defer t.writeMu.Unlock()

	now := t.time()
	var opens, updates []pending

	t.mu.Lock()
	for e := range t.dirty {
		e.record.UpdatedAt = now
		e.writtenAt = now
		e.writtenActiveAt = e.record.LastActiveAt
		p := pending{entry: e, record: e.record}
		if e.stored {
			updates = append(updates, p)
		} else {
			opens = append(opens, p)
		}
	}
	clear(t.dirty)
	t.mu.Unlock()

	var failed, written []pending
	var failure error

	for i := range opens {
		record := opens[i].record
		if err := t.storage.Open(sctx, &record); err != nil {
			failure = err
			failed = append(failed, opens[i])
			continue
		}
		written = append(written, opens[i])
	}
	for len(updates) > 0 {
		batch := updates[:min(len(updates), updateBatch)]
		updates = updates[len(batch):]
		records := make([]*Record, len(batch))
		for i := range batch {
			records[i] = &batch[i].record
		}
		if err := t.storage.Update(sctx, records); err != nil {
			failure = err
			failed = append(failed, batch...)
			continue
		}
		written = append(written, batch...)
	}

	t.mu.Lock()
	for _, p := range written {
		p.entry.stored = true
		if p.record.EndedAt != nil {
			t.finished--
		}
	}
	for _, p := range failed {
		t.dirty[p.entry] = struct{}{}
	}
	t.mu.Unlock()

	if failure != nil {
		t.app.Logger().Warn("failed to store connection log",
			logger.Fields{"records": len(failed), "error": failure.Error()})
	}
}

// Step does what Run does on a tick, and returns when it is stored. It is meant for tests, which do not call Run.
func (t *TrackerBase) Step() {
	t.tick()
	t.flush(logger.MakeLoggetContext(t.app))
}

// Recover ends the records that a stopped process left open. Run does it when it starts.
func (t *TrackerBase) Recover() {
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	if t.isClosed() {
		return
	}
	sctx := logger.MakeLoggetContext(t.app)
	if err := t.storage.CloseInstance(sctx, t.INSTANCE_ID); err != nil {
		t.app.Logger().Warn("failed to end open records of connection log", logger.Fields{"error": err.Error()})
	}
}

// sweep ends the records of instances that are gone and removes the old ones.
func (t *TrackerBase) sweep() {
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	if t.isClosed() {
		return
	}
	sctx := logger.MakeLoggetContext(t.app)
	now := t.time()

	// a live record is stored at least this often, so an older one belongs to a process that is gone
	stale := 2*seconds(t.UPDATE_PERIOD_SECONDS) + seconds(t.TICK_SECONDS) +
		seconds(max(t.MERGE_WINDOW_SECONDS, t.IDLE_TIMEOUT_SECONDS))
	if err := t.storage.CloseStale(sctx, now.Add(-stale), t.INSTANCE_ID); err != nil {
		t.app.Logger().Warn("failed to end stale records of connection log", logger.Fields{"error": err.Error()})
	}
	if t.RETENTION_DAYS > 0 {
		if _, err := t.storage.Purge(sctx, now.AddDate(0, 0, -t.RETENTION_DAYS)); err != nil {
			t.app.Logger().Warn("failed to purge connection log", logger.Fields{"error": err.Error()})
		}
	}
}

func (t *TrackerBase) isClosed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed
}

func (t *TrackerBase) Run(ctx context.Context) {
	if t.isClosed() {
		return
	}
	t.Recover()
	t.sweep()

	tick := time.NewTicker(seconds(t.TICK_SECONDS))
	defer tick.Stop()
	sweep := time.NewTicker(seconds(t.SWEEP_PERIOD_SECONDS))
	defer sweep.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.stop:
			return
		case <-t.wake:
			t.flush(logger.MakeLoggetContext(t.app))
		case <-tick.C:
			t.Step()
		case <-sweep.C:
			t.sweep()
		}
	}
}

func (t *TrackerBase) Shutdown(ctx context.Context) error {
	now := t.time()

	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	for _, e := range t.entries {
		switch {
		case e.open > 0:
			e.record.LastActiveAt = now
			t.end(e, EndShutdown, now)
		case e.closeReason != "":
			t.end(e, e.closeReason, e.record.LastActiveAt)
		default:
			t.end(e, EndShutdown, e.record.LastActiveAt)
		}
	}
	t.mu.Unlock()

	close(t.stop)
	t.flush(logger.MakeLoggetContext(t.app))
	return nil
}
