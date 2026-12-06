package db_isolation_test

import (
	"context"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/evgeniums/evgo/pkg/common"
	"github.com/evgeniums/evgo/pkg/db"
	"github.com/evgeniums/evgo/pkg/test_utils"
	"github.com/stretchr/testify/require"
)

var _, testBasePath, _, _ = runtime.Caller(0)
var testDir = filepath.Dir(testBasePath)

type Counter struct {
	common.ObjectBase
	Value int
}

// newEnv opens a database with one Counter row of value 1: on PostgreSQL when EVGO_TEST_POSTGRES_URL is set (a
// database of its own, dropped at the end), on SQLite otherwise.
func newEnv(t *testing.T) (db.DB, context.Context, string, bool) {

	config := "maindb.json"
	pg, isPg := test_utils.PostgresFromEnv(t)
	if isPg {
		config = pg.DeriveConfigFile(t, test_utils.AssetsFilePath(testDir, config), pg.CreateDatabase(t))
	}
	app, sctx := test_utils.InitAppContext(t, testDir, []interface{}{&Counter{}}, config)
	t.Cleanup(app.Close)

	c := &Counter{}
	c.InitObject()
	c.Value = 1
	require.NoError(t, app.Db().Create(sctx, c))
	return app.Db(), sctx, c.GetID(), isPg
}

func readValue(t *testing.T, h db.DBHandlers, sctx context.Context, id string) int {
	c := &Counter{}
	found, err := h.FindByField(sctx, "id", id, c)
	require.NoError(t, err)
	require.True(t, found)
	return c.Value
}

func setValue(t *testing.T, h db.DBHandlers, sctx context.Context, id string, value int) {
	require.NoError(t, h.Update(sctx, &Counter{}, db.Fields{"id": id}, db.Fields{"value": value}))
}

// TestRepeatableReadSnapshot: a transaction run with db.RepeatableRead reads one snapshot, while the default
// transaction sees what another connection committed in between (READ COMMITTED). PostgreSQL only: SQLite has no
// isolation levels, and its immediate transactions would hold the writer lock against the other connection.
func TestRepeatableReadSnapshot(t *testing.T) {

	database, sctx, id, isPg := newEnv(t)
	if !isPg {
		t.Skip(test_utils.PostgresUrlEnv + " is not set")
	}

	t.Run("default is read committed", func(t *testing.T) {
		setValue(t, database, sctx, id, 1)
		var first, second int
		require.NoError(t, database.Transaction(func(tx db.Transaction) error {
			first = readValue(t, tx, sctx, id)
			setValue(t, database, sctx, id, 2) // another connection, committed at once
			second = readValue(t, tx, sctx, id)
			return nil
		}))
		require.Equal(t, 1, first)
		require.Equal(t, 2, second, "the default transaction should see the committed change")
	})

	t.Run("repeatable read keeps the snapshot", func(t *testing.T) {
		setValue(t, database, sctx, id, 1)
		var first, second int
		require.NoError(t, database.Transaction(func(tx db.Transaction) error {
			first = readValue(t, tx, sctx, id)
			setValue(t, database, sctx, id, 2)
			second = readValue(t, tx, sctx, id)
			return nil
		}, db.RepeatableRead()))
		require.Equal(t, 1, first)
		require.Equal(t, 1, second, "the option did not reach PostgreSQL: the second read saw the other commit")
		require.Equal(t, 2, readValue(t, database, sctx, id), "the change must be committed once the snapshot ends")
	})

	t.Run("a write inside the transaction commits", func(t *testing.T) {
		setValue(t, database, sctx, id, 5)
		require.NoError(t, database.Transaction(func(tx db.Transaction) error {
			setValue(t, tx, sctx, id, 6)
			return nil
		}, db.RepeatableRead()))
		require.Equal(t, 6, readValue(t, database, sctx, id))
	})
}

// TestRepeatableReadIgnoredOnSqlite: the option is accepted everywhere; where the database has no such levels it is
// dropped and the transaction behaves as always (commits, rolls back).
func TestRepeatableReadAcceptedEverywhere(t *testing.T) {

	database, sctx, id, _ := newEnv(t)

	require.NoError(t, database.Transaction(func(tx db.Transaction) error {
		setValue(t, tx, sctx, id, 3)
		return nil
	}, db.RepeatableRead()))
	require.Equal(t, 3, readValue(t, database, sctx, id))

	err := database.Transaction(func(tx db.Transaction) error {
		setValue(t, tx, sctx, id, 4)
		return context.Canceled
	}, db.RepeatableRead())
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 3, readValue(t, database, sctx, id), "a failed handler must roll back")
}
