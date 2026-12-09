package op_context

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/evgeniums/evgo/pkg/app_context"
	"github.com/evgeniums/evgo/pkg/cache"
	"github.com/evgeniums/evgo/pkg/common"
	"github.com/evgeniums/evgo/pkg/db"
	"github.com/evgeniums/evgo/pkg/event_dispatcher"
	"github.com/evgeniums/evgo/pkg/generic_error"
	"github.com/evgeniums/evgo/pkg/logger"
	"github.com/evgeniums/evgo/pkg/oplog"
	"github.com/evgeniums/evgo/pkg/utils"
)

const AutoUserType string = "auto"

type CallContext interface {
	Method() string
	Error() error
	Message() string

	SetError(err error) error
	SetErrorStr(err string) error
	SetMessage(msg string)

	SetLoggerField(name string, value interface{})
	AddLoggerFields(fields logger.Fields)
	UnsetLoggerField(name string)
	LoggerFields() logger.Fields

	// SetFrameworkFrame marks this frame as belonging to transport/auth/interceptor plumbing
	// rather than application code. Framework frames are trimmed from the displayed "stack" log
	// field unless the whole path consists of them (i.e. a log originates inside framework code
	// itself), in which case the full path is shown.
	SetFrameworkFrame(enable bool)
	IsFrameworkFrame() bool

	logger.WithLogger
}

type Origin interface {
	App() string
	SetApp(string)
	Name() string
	SetName(string)
	Source() string
	SetSource(string)
	SessionClient() string
	SetSessionClient(string)
	User() string
	SetUser(string)
	UserType() string
	SetUserType(string)
}

type Context interface {
	app_context.WithApp
	common.WithName
	logger.WithLogger
	db.WithDB

	MainDB() db.DB
	MainLogger() logger.Logger

	DbTransaction() db.Transaction
	SetDbTransaction(tx db.Transaction)
	ClearDbTransaction()

	// AddDbTransactionHook adds a hook that ExecDbTransaction runs once the open transaction has ended, whether it
	// committed, rolled back or panicked. It returns false and keeps nothing when no transaction is open: a caller
	// outside a transaction does its own after-write work.
	AddDbTransactionHook(hook DbTransactionHook) bool
	// TakeDbTransactionHooks returns the hooks added to the current transaction and forgets them.
	TakeDbTransactionHooks() []DbTransactionHook
	SetOverrideDb(db db.DBHandlers)
	OverrideDb() db.DBHandlers

	Cache() cache.Cache
	SetCache(cache.Cache)

	ErrorManager() generic_error.ErrorManager
	SetErrorManager(manager generic_error.ErrorManager)

	MakeGenericError(code string) generic_error.Error

	SetID(id string)
	ID() string

	TraceInMethod(methodName string, fields ...logger.Fields) CallContext
	// TraceInFrameworkMethod is like TraceInMethod, but marks the pushed frame as a framework
	// frame (transport, auth, interceptors) rather than application code. Use it only at the
	// call sites that implement request plumbing, not in service/controller code.
	TraceInFrameworkMethod(methodName string, fields ...logger.Fields) CallContext
	TraceOutMethod()

	SetGenericError(err generic_error.Error, override ...bool)
	GenericError() generic_error.Error
	SetGenericErrorCode(code string, override ...bool)

	Tr(phrase string) string

	SetLoggerField(name string, value interface{})
	AddLoggerFields(fields logger.Fields)
	LoggerFields() logger.Fields
	UnsetLoggerField(name string)

	SetErrorAsWarn(enable bool)

	Oplog(o oplog.Oplog)
	SetOplogHandler(handler OplogHandler)
	OplogHandler() OplogHandler
	SetOplogWriter(writer oplog.OplogController)
	OplogWriter() oplog.OplogController

	SetOrigin(o Origin)
	Origin() Origin

	EventDispatcher() event_dispatcher.Dispatcher

	ClearError()
	Reset()
	DumpLog(successMessage ...string)
	Close(sctx context.Context, successMessage ...string)
}

func SetGenericErrorCode(ctx Context, code string) error {
	ctx.SetGenericErrorCode(code)
	return ctx.GenericError()
}

// DbTransactionHook is run by ExecDbTransaction after the transaction it was added to has ended. committed is true
// only after a successful commit; it is false after a rollback, a failed commit or a panic in the handler.
type DbTransactionHook = func(committed bool)

// ExecDbTransaction runs handler in a database transaction of the op context. The optional options (db.RepeatableRead)
// set the isolation level on PostgreSQL; SQLite ignores them. The hooks added to the transaction
// (Context.AddDbTransactionHook) run after it has ended, also when the handler panics; the panic then goes on.
func ExecDbTransaction(sctx context.Context, handler func() error, opts ...*sql.TxOptions) error {

	ctx := OpContext[Context](sctx)
	if ctx.DbTransaction() != nil {
		return errors.New("nested transactions not supported")
	}

	committed := false
	defer func() {
		runDbTransactionHooks(ctx, ctx.TakeDbTransactionHooks(), committed)
	}()

	h := func(tx db.Transaction) error {

		ctx.SetDbTransaction(tx)
		defer ctx.ClearDbTransaction()

		return handler()
	}
	err := DB(ctx).Transaction(h, opts...)
	committed = err == nil
	return err
}

// runDbTransactionHooks runs every hook in the order they were added. A hook that panics is logged and does not keep
// the others from running.
func runDbTransactionHooks(ctx Context, hooks []DbTransactionHook, committed bool) {
	for _, hook := range hooks {
		func() {
			defer func() {
				if r := recover(); r != nil {
					ctx.Logger().Error("database transaction hook panicked", fmt.Errorf("%v", r))
				}
			}()
			hook(committed)
		}()
	}
}

type WithCtx interface {
	Ctx() Context
}

type CallContextBuilder = func(methodName string, parentLogger logger.Logger, fields ...logger.Fields) CallContext

type OplogHandler = func() oplog.OplogController

func DB(c Context, forceMainDb ...bool) db.DBHandlers {
	if c.DbTransaction() != nil {
		return c.DbTransaction()
	}
	if c.OverrideDb() != nil {
		return c.OverrideDb()
	}
	if utils.OptionalArg(false, forceMainDb...) {
		return c.MainDB()
	}
	return c.Db()
}

type OpContextKey struct{}

func WrapOpContext(ctx context.Context, opContext Context) context.Context {
	newCtx := context.WithValue(ctx, OpContextKey{}, opContext)
	newCtx = logger.WrapOpContext(newCtx, opContext)
	return newCtx
}

func MakeOpContext(opContext Context) context.Context {
	newCtx := context.WithValue(context.Background(), OpContextKey{}, opContext)
	newCtx = logger.WrapOpContext(newCtx, opContext)
	return newCtx
}

func OpContext[T Context](ctx context.Context) T {
	v, _ := ctx.Value(OpContextKey{}).(T)
	return v
}
