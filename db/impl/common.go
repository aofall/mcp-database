package impl

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"time"

	"dm"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	oraclenet "github.com/sijms/go-ora/v2/network"
)

const DefaultExecutionTimeout = 30 * time.Second

const databaseStartupTimeout = 10 * time.Second
const cancelStatementTimeout = time.Second

var (
	errCancelBackendMismatch    = errors.New("cancellation connection reached a different database server")
	errCancelSessionUnavailable = errors.New("database session for cancellation is unavailable")
)

type queryContextExecutor interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func configurePool(db *sql.DB) {
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
}

func pingStartupDatabase(ctx context.Context, db *sql.DB) error {
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		}
		return fmt.Errorf("startup ping: %w", err)
	}
	return nil
}

func closeSocketOnCancel(ctx context.Context, socket net.Conn) func() error {
	stop := context.AfterFunc(ctx, func() { _ = socket.Close() })
	return func() error {
		stopped := stop()
		ctxErr := ctx.Err()
		if stopped && ctxErr == nil {
			return nil
		}
		_ = socket.Close()
		if ctxErr != nil {
			return ctxErr
		}
		return driver.ErrBadConn
	}
}

func timeoutMilliseconds(timeout time.Duration, maximum int64) string {
	if timeout <= 0 {
		timeout = DefaultExecutionTimeout
	}
	return strconv.FormatInt(min(maximum, max(1, timeout.Milliseconds())), 10)
}

func configureCancellationPool(pool *sql.DB) {
	pool.SetMaxOpenConns(4)
	pool.SetMaxIdleConns(0)
}

func discardConnection(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
}

func watchSessionCancellation(ctx context.Context, conn *sql.Conn, database string, cancelStatement func(context.Context) (string, error)) (context.Context, func(discard bool)) {
	// Keep the physical session alive while the other connection cancels the SQL.
	queryCtx, cancelQuery := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		started := time.Now()
		defer close(done)
		defer cancelQuery()
		cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cancelStatementTimeout)
		defer cancel()
		if stage, err := cancelStatement(cancelCtx); err != nil {
			log.Printf("%s statement cancellation failed stage=%s elapsed=%s trigger=%q %s", database, stage,
				time.Since(started).Round(time.Millisecond), ctx.Err(), databaseFailureDetails(err))
		}
	})
	return queryCtx, func(discard bool) {
		if !stop() {
			<-done
			discard = true
		}
		if discard {
			discardConnection(conn)
		}
		cancelQuery()
		_ = conn.Close()
	}
}

func databaseFailureDetails(err error) string {
	var mysqlErr *mysql.MySQLError
	var damengErr *dm.DmError
	var oracleErr *oraclenet.OracleError
	var networkErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "reason=deadline_exceeded"
	case errors.Is(err, context.Canceled):
		return "reason=context_canceled"
	case errors.Is(err, errCancelBackendMismatch):
		return "reason=backend_mismatch"
	case errors.Is(err, errCancelSessionUnavailable):
		return "reason=session_unavailable"
	case errors.Is(err, driver.ErrBadConn):
		return "reason=bad_connection"
	case errors.As(err, &mysqlErr):
		return fmt.Sprintf("reason=database_error code=%d", mysqlErr.Number)
	case errors.As(err, &damengErr):
		return fmt.Sprintf("reason=database_error code=%d", damengErr.ErrCode)
	case errors.As(err, &oracleErr):
		return fmt.Sprintf("reason=database_error code=%d", oracleErr.ErrCode)
	case errors.As(err, &networkErr):
		if networkErr.Timeout() {
			return "reason=network_timeout"
		}
		return "reason=network_error"
	default:
		return fmt.Sprintf("reason=unexpected_error error_type=%T", err)
	}
}

func IsStatementTimeout(err error) bool {
	var mySQLError *mysql.MySQLError
	if errors.As(err, &mySQLError) {
		return mySQLError.Number == 3024 || mySQLError.Number == 1969
	}
	var oracleError *oraclenet.OracleError
	if errors.As(err, &oracleError) {
		return oracleError.ErrCode == 40 || oracleError.ErrCode == 56735
	}
	return false
}

func IsStatementCanceled(err error) bool {
	var pgError *pgconn.PgError
	// PostgreSQL uses this SQLSTATE for both statement timeout and external cancellation.
	return errors.As(err, &pgError) && pgError.Code == "57014"
}

func closeRows(rows *sql.Rows, errp *error) {
	if rows == nil {
		return
	}
	if closeErr := rows.Close(); closeErr != nil && *errp == nil {
		*errp = closeErr
	}
}

func validateReadOnlyQuery(query string, action string) (string, error) {
	query = strings.TrimSpace(query)
	upperQuery := strings.ToUpper(query)
	if !strings.HasPrefix(upperQuery, "SELECT") && !strings.HasPrefix(upperQuery, "WITH") {
		return "", fmt.Errorf("%s only supports SELECT or WITH statements", action)
	}
	return query, nil
}

const setTransactionReadOnly = "SET TRANSACTION READ ONLY"

func readSelectInTransaction(requestCtx, queryCtx context.Context, conn *sql.Conn, opts sql.TxOptions, setupStatement, query string, maxRows int, markDiscard func()) (columns []string, results []map[string]any, truncated bool, err error) {
	if err := requestCtx.Err(); err != nil {
		return nil, nil, false, err
	}
	tx, err := conn.BeginTx(queryCtx, &opts)
	if err != nil {
		markDiscard()
		return nil, nil, false, fmt.Errorf("begin read-only transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil {
			markDiscard()
			if err == nil {
				err = fmt.Errorf("roll back read-only transaction: %w", rollbackErr)
			}
		}
	}()
	if setupStatement != "" {
		if err := requestCtx.Err(); err != nil {
			return nil, nil, false, err
		}
		if _, err := tx.ExecContext(queryCtx, setupStatement); err != nil {
			return nil, nil, false, fmt.Errorf("set transaction read-only: %w", err)
		}
	}
	if err := requestCtx.Err(); err != nil {
		return nil, nil, false, err
	}
	return readSelect(queryCtx, tx, query, maxRows)
}

func readSelect(ctx context.Context, db queryContextExecutor, query string, maxRows int) (columns []string, results []map[string]any, truncated bool, err error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, nil, false, err
	}
	defer closeRows(rows, &err)

	columns, err = rows.Columns()
	if err != nil {
		return nil, nil, false, err
	}

	count := 0
	for rows.Next() {
		if count >= maxRows {
			truncated = true
			break
		}

		values := make([]any, len(columns))
		valuePtrs := make([]any, len(columns))
		for i := range columns {
			valuePtrs[i] = &values[i]
		}

		if err := rows.Scan(valuePtrs...); err != nil {
			return nil, nil, false, err
		}

		rowMap := make(map[string]any)
		for i, col := range columns {
			if b, ok := values[i].([]byte); ok {
				rowMap[col] = string(b)
			} else {
				rowMap[col] = values[i]
			}
		}
		results = append(results, rowMap)
		count++
	}
	if err := rows.Err(); err != nil {
		return nil, nil, false, err
	}

	return columns, results, truncated, nil
}

func formatRowsAsTSV(rows *sql.Rows) (string, error) {
	columns, err := rows.Columns()
	if err != nil {
		return "", err
	}

	var builder strings.Builder
	builder.WriteString(strings.Join(columns, "\t"))
	builder.WriteString("\n")

	for rows.Next() {
		values := make([]any, len(columns))
		valuePtrs := make([]any, len(columns))
		for i := range columns {
			valuePtrs[i] = &values[i]
		}
		if err := rows.Scan(valuePtrs...); err != nil {
			return "", err
		}

		for i, value := range values {
			if i > 0 {
				builder.WriteString("\t")
			}
			builder.WriteString(formatExplainValue(value))
		}
		builder.WriteString("\n")
	}
	if err := rows.Err(); err != nil {
		return "", err
	}

	return builder.String(), nil
}

func formatExplainValue(value any) string {
	switch v := value.(type) {
	case nil:
		return "NULL"
	case []byte:
		return string(v)
	case time.Time:
		return v.Format(time.RFC3339)
	default:
		return fmt.Sprint(v)
	}
}
