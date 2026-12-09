package db_test

import (
	"context"
	"errors"
	"testing"

	"github.com/evgeniums/evgo/pkg/app_context"
	"github.com/evgeniums/evgo/pkg/db"
	"github.com/evgeniums/evgo/pkg/op_context"
	"github.com/evgeniums/evgo/pkg/test_utils"
	"github.com/evgeniums/evgo/pkg/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hookRun records one run of a transaction hook.
type hookRun struct {
	name      string
	committed bool
	inTx      bool
}

// recorder hands out hooks that append their runs to one list.
type recorder struct {
	ctx  op_context.Context
	runs []hookRun
}

func (r *recorder) hook(name string) op_context.DbTransactionHook {
	return func(committed bool) {
		r.runs = append(r.runs, hookRun{name: name, committed: committed, inTx: r.ctx.DbTransaction() != nil})
	}
}

func createSample(t *testing.T, sctx context.Context, field1 string) {
	ctx := op_context.OpContext[op_context.Context](sctx)
	doc := &SampleModel2{}
	doc.InitObject()
	doc.Field1 = field1
	require.NoError(t, op_context.DB(ctx).Create(sctx, doc))
}

func sampleExists(t *testing.T, app app_context.Context, field1 string) bool {
	_, sctx := test_utils.SimpleOpContext(app, "check")
	doc := &SampleModel2{}
	found, err := app.Db().FindByFields(sctx, db.Fields{"field1": field1}, doc)
	require.NoError(t, err)
	return found
}

// A hook runs once the transaction has committed: it is told so, the transaction is no longer the context's, and
// another context already sees the row.
func TestTransactionHookAfterCommit(t *testing.T) {
	app, _ := test_utils.InitAppContext(t, testDir, dbModels(), "maindb.json")
	defer app.Close()
	ctx, sctx := test_utils.SimpleOpContext(app, "commit")
	rec := &recorder{ctx: ctx}

	key := utils.GenerateID()
	seenInHook := false
	err := op_context.ExecDbTransaction(sctx, func() error {
		createSample(t, sctx, key)
		require.True(t, ctx.AddDbTransactionHook(rec.hook("first")))
		require.True(t, ctx.AddDbTransactionHook(func(committed bool) { seenInHook = sampleExists(t, app, key) }))
		assert.Empty(t, rec.runs, "no hook runs before the transaction ends")
		return nil
	})
	require.NoError(t, err)

	require.Equal(t, []hookRun{{name: "first", committed: true, inTx: false}}, rec.runs)
	assert.True(t, seenInHook, "the row is committed when the hook runs")
}

// A handler error rolls back, and the hook is told the transaction did not commit.
func TestTransactionHookAfterRollback(t *testing.T) {
	app, _ := test_utils.InitAppContext(t, testDir, dbModels(), "maindb.json")
	defer app.Close()
	ctx, sctx := test_utils.SimpleOpContext(app, "rollback")
	rec := &recorder{ctx: ctx}

	key := utils.GenerateID()
	handlerErr := errors.New("handler failed")
	err := op_context.ExecDbTransaction(sctx, func() error {
		createSample(t, sctx, key)
		require.True(t, ctx.AddDbTransactionHook(rec.hook("first")))
		return handlerErr
	})
	require.ErrorIs(t, err, handlerErr)

	require.Equal(t, []hookRun{{name: "first", committed: false, inTx: false}}, rec.runs)
	assert.False(t, sampleExists(t, app, key), "the row was rolled back")
}

// A panic in the handler rolls back, the hooks still run, and the panic goes on to the caller unchanged.
func TestTransactionHookAfterPanic(t *testing.T) {
	app, _ := test_utils.InitAppContext(t, testDir, dbModels(), "maindb.json")
	defer app.Close()
	ctx, sctx := test_utils.SimpleOpContext(app, "panic")
	rec := &recorder{ctx: ctx}

	key := utils.GenerateID()
	require.PanicsWithValue(t, "handler panic", func() {
		_ = op_context.ExecDbTransaction(sctx, func() error {
			createSample(t, sctx, key)
			require.True(t, ctx.AddDbTransactionHook(rec.hook("first")))
			require.True(t, ctx.AddDbTransactionHook(func(bool) { panic("hook panic") }))
			require.True(t, ctx.AddDbTransactionHook(rec.hook("third")))
			panic("handler panic")
		})
	})

	require.Equal(t, []hookRun{{name: "first", committed: false}, {name: "third", committed: false}}, rec.runs,
		"every hook runs, a panicking hook neither stops the others nor replaces the handler's panic")
	assert.False(t, sampleExists(t, app, key), "the row was rolled back")
	assert.Nil(t, ctx.DbTransaction())
}

// Hooks run in the order they were added, and one that panics does not keep the next from running or fail the commit.
func TestTransactionHooksOrderAndPanickingHook(t *testing.T) {
	app, _ := test_utils.InitAppContext(t, testDir, dbModels(), "maindb.json")
	defer app.Close()
	ctx, sctx := test_utils.SimpleOpContext(app, "order")
	rec := &recorder{ctx: ctx}

	key := utils.GenerateID()
	err := op_context.ExecDbTransaction(sctx, func() error {
		createSample(t, sctx, key)
		require.True(t, ctx.AddDbTransactionHook(rec.hook("first")))
		require.True(t, ctx.AddDbTransactionHook(func(bool) { panic("hook panic") }))
		require.True(t, ctx.AddDbTransactionHook(rec.hook("third")))
		return nil
	})
	require.NoError(t, err)

	require.Equal(t, []hookRun{{name: "first", committed: true}, {name: "third", committed: true}}, rec.runs)
	assert.True(t, sampleExists(t, app, key))
}

// Outside a transaction a hook is refused and kept nowhere: a later transaction on the same context does not run it.
func TestTransactionHookOutsideTransaction(t *testing.T) {
	app, _ := test_utils.InitAppContext(t, testDir, dbModels(), "maindb.json")
	defer app.Close()
	ctx, sctx := test_utils.SimpleOpContext(app, "outside")
	rec := &recorder{ctx: ctx}

	require.False(t, ctx.AddDbTransactionHook(rec.hook("outside")))
	assert.Empty(t, ctx.TakeDbTransactionHooks())

	require.NoError(t, op_context.ExecDbTransaction(sctx, func() error { return nil }))
	assert.Empty(t, rec.runs)
}

// The hooks of one transaction run once, at its end; the next transaction on the same context runs only its own.
func TestTransactionHooksDoNotCarryOver(t *testing.T) {
	app, _ := test_utils.InitAppContext(t, testDir, dbModels(), "maindb.json")
	defer app.Close()
	ctx, sctx := test_utils.SimpleOpContext(app, "carry")
	rec := &recorder{ctx: ctx}

	require.NoError(t, op_context.ExecDbTransaction(sctx, func() error {
		require.True(t, ctx.AddDbTransactionHook(rec.hook("first tx")))
		return nil
	}))
	require.Error(t, op_context.ExecDbTransaction(sctx, func() error {
		require.True(t, ctx.AddDbTransactionHook(rec.hook("second tx")))
		return errors.New("second fails")
	}))
	require.NoError(t, op_context.ExecDbTransaction(sctx, func() error { return nil }))

	require.Equal(t, []hookRun{{name: "first tx", committed: true}, {name: "second tx", committed: false}}, rec.runs)
}

// A refused nested call neither runs nor takes the hooks of the open transaction: they run once, when it ends.
func TestTransactionHooksNestedCallRefused(t *testing.T) {
	app, _ := test_utils.InitAppContext(t, testDir, dbModels(), "maindb.json")
	defer app.Close()
	ctx, sctx := test_utils.SimpleOpContext(app, "nested")
	rec := &recorder{ctx: ctx}

	require.NoError(t, op_context.ExecDbTransaction(sctx, func() error {
		require.True(t, ctx.AddDbTransactionHook(rec.hook("outer")))
		nestedErr := op_context.ExecDbTransaction(sctx, func() error {
			t.Fatal("a nested handler must not run")
			return nil
		})
		require.Error(t, nestedErr)
		assert.Empty(t, rec.runs, "the refused nested call ran a hook of the open transaction")
		return nil
	}))

	require.Equal(t, []hookRun{{name: "outer", committed: true}}, rec.runs)
}
