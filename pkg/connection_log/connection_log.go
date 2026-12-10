// Package connection_log records who connected to a server, from where and for how long.
//
// A Tracker keeps the live connections in memory and writes them to a Storage from its own goroutine, so a request or a
// stream never waits for the log. A connection is one record per Key: streams that are closed and reopened within the
// merge window, and unary requests, extend the same record. The log is informative: a write that fails is retried, an
// entry over the limit is dropped, and neither ever fails an authentication.
package connection_log

import (
	"context"
	"time"
)

// Why a record ended.
const (
	EndClosed   = "closed"   // the last stream was closed and not reopened within the merge window
	EndIdle     = "idle"     // only requests were made, and none for the idle timeout
	EndCutOff   = "cut_off"  // the server closed the streams of a stopped login
	EndShutdown = "shutdown" // the server stopped
	EndCrashed  = "crashed"  // the process that kept the record stopped without closing it
)

// FlagConcurrent marks a record of a login that was connected from two places at the same time for long, which a copy
// of the client's data does.
const FlagConcurrent = "concurrent"

// Key tells connections apart: requests and streams with the same key belong to one record.
type Key struct {
	Tenancy   string `gorm:"column:tenancy" json:"tenancy,omitempty"`
	User      string `gorm:"column:user_id;index:idx_connlog_user,priority:1" json:"user"`
	Login     string `gorm:"column:login;index:idx_connlog_login,priority:1" json:"login"`
	Ip        string `gorm:"column:ip;index:idx_connlog_ip,priority:1" json:"ip"`
	UserAgent string `gorm:"column:user_agent" json:"user_agent"`
	// Kind says what the connection is for, e.g. the kind of the login or the scope of its token.
	Kind string `gorm:"column:kind" json:"kind"`
}

// Record is one connection. It is also the database model of the "db" storage.
type Record struct {
	// ID is made by utils.GenerateID(), which starts with the time: records are paged by it, newest first.
	ID string `gorm:"primary_key;index:idx_connlog_user,priority:2;index:idx_connlog_login,priority:2;index:idx_connlog_ip,priority:2" json:"id"`
	// InstanceId is the server process that keeps the record.
	InstanceId string `gorm:"column:instance_id;index:idx_connlog_instance,priority:1" json:"instance_id"`
	Key        `gorm:"embedded"`
	// Device is what the application knows about the device, as it was when the record was started.
	Device       map[string]string `gorm:"column:device;serializer:json;type:text" json:"device,omitempty"`
	StartedAt    time.Time         `gorm:"column:started_at" json:"started_at"`
	LastActiveAt time.Time         `gorm:"column:last_active_at;index:idx_connlog_open,priority:2;index:idx_connlog_active" json:"last_active_at"`
	EndedAt      *time.Time        `gorm:"column:ended_at;index:idx_connlog_open,priority:1;index:idx_connlog_instance,priority:2" json:"ended_at,omitempty"`
	EndReason    string            `gorm:"column:end_reason" json:"end_reason,omitempty"`
	Flags        string            `gorm:"column:flags" json:"flags,omitempty"`
	// Streams is how many streams were opened, Reconnects how many times a stream was opened after all of them were
	// closed, and Requests how many times the login was authenticated, stream openings included.
	Streams    int       `gorm:"column:streams" json:"streams"`
	Reconnects int       `gorm:"column:reconnects" json:"reconnects"`
	Requests   int       `gorm:"column:requests" json:"requests"`
	CreatedAt  time.Time `gorm:"column:created_at;autoCreateTime:false" json:"created_at"`
	UpdatedAt  time.Time `gorm:"column:updated_at;autoUpdateTime:false" json:"updated_at"`
}

func (Record) TableName() string {
	return "connection_logs"
}

// DbModels are the models the "db" storage needs to be migrated.
func DbModels() []interface{} {
	return []interface{}{&Record{}}
}

// Storage keeps records. The contexts it gets carry a logger. The calls of one tracker never run at the same time.
type Storage interface {
	// Open stores a new record.
	Open(sctx context.Context, record *Record) error
	// Update stores what changes in the life of records that were opened.
	Update(sctx context.Context, records []*Record) error
	// CloseInstance ends the records that an instance left open, at the time each was last active.
	CloseInstance(sctx context.Context, instanceId string) error
	// CloseStale ends the open records of other instances that were not active since before.
	CloseStale(sctx context.Context, before time.Time, exceptInstanceId string) error
	// Purge removes the records that were last active before the time, and returns how many.
	Purge(sctx context.Context, before time.Time) (int, error)
}

// Filter selects records for Reader.List. Empty fields select everything.
type Filter struct {
	User  string
	Login string
	Ip    string
	// Since selects the records that were still active at that time or later.
	Since time.Time
	// After is the key that a previous call returned: the page after it.
	After string
	Limit int
}

// Reader reads records, newest first.
type Reader interface {
	// List returns a page of records and, when there are more, the key to pass as Filter.After for the next page.
	List(sctx context.Context, filter Filter) ([]Record, string, error)
}

// Tracker follows connections. Its methods that are called for requests and streams only touch memory.
type Tracker interface {
	// StreamOpened counts a stream. The handle is passed to StreamClosed.
	StreamOpened(key Key, device map[string]string) *Handle
	// StreamClosed takes a stream out. The reason is EndClosed or EndCutOff. A nil handle is ignored.
	StreamClosed(handle *Handle, reason string)
	// Request notes an authenticated request.
	Request(key Key, device map[string]string)
	// Refused records an attempt that the application turned down, with its own reason as the end reason. The record
	// stands alone: it starts and ends now and no other activity of the key extends it.
	Refused(key Key, device map[string]string, reason string)
	// Run keeps the storage up to date until Shutdown is called or the context ends.
	Run(ctx context.Context)
	// Shutdown ends the records that are open and stores them.
	Shutdown(ctx context.Context) error
}
