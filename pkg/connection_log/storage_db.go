package connection_log

import (
	"context"
	"time"

	"github.com/evgeniums/evgo/pkg/app_context"
	"github.com/evgeniums/evgo/pkg/db"
)

const (
	DefaultListLimit = 100

	purgeBatch = 1000
)

// DbStorage keeps records in the table connection_logs of the application's database. All times are stored in UTC, so
// that they compare the same on every database.
type DbStorage struct {
	app app_context.Context
}

func NewDbStorage(app app_context.Context) *DbStorage {
	return &DbStorage{app: app}
}

func (d *DbStorage) Open(sctx context.Context, record *Record) error {
	// a row that was stored by an attempt that reported a failure is not an error
	_, err := d.app.Db().CreateDup(sctx, record, true)
	return err
}

func (d *DbStorage) Update(sctx context.Context, records []*Record) error {
	return d.app.Db().Transaction(func(tx db.Transaction) error {
		for _, r := range records {
			err := tx.Update(sctx, &Record{}, db.Fields{"id": r.ID}, db.Fields{
				"last_active_at": r.LastActiveAt,
				"ended_at":       r.EndedAt,
				"end_reason":     r.EndReason,
				"flags":          r.Flags,
				"streams":        r.Streams,
				"reconnects":     r.Reconnects,
				"requests":       r.Requests,
				"updated_at":     r.UpdatedAt,
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func (d *DbStorage) CloseInstance(sctx context.Context, instanceId string) error {
	return d.app.Db().Exec(sctx,
		"UPDATE connection_logs SET ended_at = last_active_at, end_reason = ?, updated_at = ? WHERE instance_id = ? AND ended_at IS NULL",
		EndCrashed, time.Now().UTC(), instanceId)
}

func (d *DbStorage) CloseStale(sctx context.Context, before time.Time, exceptInstanceId string) error {
	return d.app.Db().Exec(sctx,
		"UPDATE connection_logs SET ended_at = last_active_at, end_reason = ?, updated_at = ? WHERE ended_at IS NULL AND last_active_at < ? AND instance_id <> ?",
		EndCrashed, time.Now().UTC(), before.UTC(), exceptInstanceId)
}

func (d *DbStorage) Purge(sctx context.Context, before time.Time) (int, error) {
	total := 0
	for {
		filter := db.NewFilter()
		filter.AddInterval("last_active_at", nil, before.UTC())
		filter.Intervals["last_active_at"].ToOpen = true
		filter.NoLimit = true
		filter.Limit = purgeBatch

		var rows []Record
		_, err := d.app.Db().FindWithFilter(sctx, filter, &rows)
		if err != nil {
			return total, err
		}
		if len(rows) == 0 {
			return total, nil
		}
		ids := make([]string, len(rows))
		for i, r := range rows {
			ids[i] = r.ID
		}
		err = d.app.Db().Exec(sctx, "DELETE FROM connection_logs WHERE id IN ?", ids)
		if err != nil {
			return total, err
		}
		total += len(rows)
		if len(rows) < purgeBatch {
			return total, nil
		}
	}
}

func (d *DbStorage) List(sctx context.Context, filter Filter) ([]Record, string, error) {

	limit := filter.Limit
	if limit <= 0 {
		limit = DefaultListLimit
	}

	f := db.NewFilter()
	if filter.User != "" {
		f.AddField("user_id", filter.User)
	}
	if filter.Login != "" {
		f.AddField("login", filter.Login)
	}
	if filter.Ip != "" {
		f.AddField("ip", filter.Ip)
	}
	if !filter.Since.IsZero() {
		f.AddInterval("last_active_at", filter.Since.UTC(), nil)
	}
	if filter.After != "" {
		f.AddInterval("id", nil, filter.After)
		f.Intervals["id"].ToOpen = true
	}
	f.SetSorting("id", db.SORT_DESC)
	f.NoLimit = true
	f.Limit = limit + 1

	var rows []Record
	_, err := d.app.Db().FindWithFilter(sctx, f, &rows)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		next = rows[limit-1].ID
	}
	return rows, next, nil
}
