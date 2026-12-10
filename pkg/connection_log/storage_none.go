package connection_log

import (
	"context"
	"time"
)

// NoneStorage keeps nothing. The tracker still follows connections in memory, e.g. to warn of concurrent ones.
type NoneStorage struct{}

func (NoneStorage) Open(context.Context, *Record) error                 { return nil }
func (NoneStorage) Update(context.Context, []*Record) error             { return nil }
func (NoneStorage) CloseInstance(context.Context, string) error         { return nil }
func (NoneStorage) CloseStale(context.Context, time.Time, string) error { return nil }
func (NoneStorage) Purge(context.Context, time.Time) (int, error)       { return 0, nil }
