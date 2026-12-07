package impl

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	mysql "github.com/go-sql-driver/mysql"
)

type MySQLDriver struct {
	db         *sql.DB
	cancelPool *sql.DB
}

type MySQLConfig struct {
	User             string
	Password         string
	Host             string
	Port             int
	Database         string
	Charset          string
	ExecutionTimeout time.Duration
}

func NewMySQLDriver(cfg MySQLConfig) (*MySQLDriver, error) {
	charset := cfg.Charset
	if charset == "" {
		charset = "utf8mb4"
	}

	dsn := mysql.NewConfig()
	dsn.User = cfg.User
	dsn.Passwd = cfg.Password
	dsn.Net = "tcp"
	dsn.Addr = fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)
	dsn.DBName = cfg.Database
	dsn.ParseTime = true
	dsn.Params = map[string]string{
		"charset": charset,
	}
	dsn, err := mysql.ParseDSN(dsn.FormatDSN())
	if err != nil {
		return nil, err
	}
	cancelConnector, err := mysql.NewConnector(dsn)
	if err != nil {
		return nil, err
	}
	dsn.Params = map[string]string{
		"max_execution_time": timeoutMilliseconds(cfg.ExecutionTimeout, math.MaxUint32),
	}
	connector, err := mysql.NewConnector(dsn)
	if err != nil {
		return nil, err
	}

	db := sql.OpenDB(connector)
	ctx, cancel := context.WithTimeout(context.Background(), databaseStartupTimeout)
	defer cancel()
	if err := pingStartupDatabase(ctx, db); err != nil {
		var mySQLError *mysql.MySQLError
		if !errors.As(err, &mySQLError) || mySQLError.Number != 1193 {
			return nil, err
		}
		// MariaDB and older MySQL versions can still terminate the timed-out connection.
		db = sql.OpenDB(cancelConnector)
		if err := pingStartupDatabase(ctx, db); err != nil {
			return nil, err
		}
	}
	configurePool(db)
	cancelPool := sql.OpenDB(cancelConnector)
	configureCancellationPool(cancelPool)

	return &MySQLDriver{db: db, cancelPool: cancelPool}, nil
}

const mysqlServerIdentity = "CONCAT_WS('/', @@hostname, @@port, @@server_id)"
const mysqlSessionIdentityQuery = "SELECT CONNECTION_ID(), " + mysqlServerIdentity
const mysqlNoSuchThreadError = 1094

type mysqlQueryConnection struct {
	*sql.Conn
	requestCtx context.Context
}

func (c *mysqlQueryConnection) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if err := c.requestCtx.Err(); err != nil {
		return nil, err
	}
	return c.Conn.QueryContext(ctx, query, args...)
}

func (m *MySQLDriver) startOperation(ctx context.Context) (*mysqlQueryConnection, context.Context, func(discard bool), error) {
	conn, err := m.db.Conn(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	var id uint64
	var server string
	if err := conn.QueryRowContext(ctx, mysqlSessionIdentityQuery).Scan(&id, &server); err != nil {
		_ = conn.Close()
		return nil, nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = conn.Close()
		return nil, nil, nil, err
	}
	finished := make(chan struct{})
	queryCtx, release := watchSessionCancellation(ctx, conn, "MySQL", func(cancelCtx context.Context) (string, error) {
		return m.cancelConnection(cancelCtx, id, server, finished)
	})
	return &mysqlQueryConnection{Conn: conn, requestCtx: ctx}, queryCtx, func(discard bool) {
		close(finished)
		release(discard)
	}, nil
}

func (m *MySQLDriver) cancelConnection(ctx context.Context, id uint64, server string, finished <-chan struct{}) (string, error) {
	select {
	case <-finished:
		return "", nil
	default:
	}
	control, err := m.cancelPool.Conn(ctx)
	if err != nil {
		return "acquire_control_connection", err
	}
	defer control.Close()
	var controlServer string
	if err := control.QueryRowContext(ctx, "SELECT "+mysqlServerIdentity).Scan(&controlServer); err != nil {
		return "identify_backend", err
	}
	if controlServer != server {
		return "identify_backend", errCancelBackendMismatch
	}
	select {
	case <-finished:
		return "", nil
	default:
	}
	// The target connection is reserved until this cancellation completes and is then discarded.
	_, err = control.ExecContext(ctx, "KILL CONNECTION "+strconv.FormatUint(id, 10))
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) && mysqlErr.Number == mysqlNoSuchThreadError {
		return "", nil
	}
	return "cancel_connection", err
}

func (m *MySQLDriver) ExecuteSelect(ctx context.Context, query string, maxRows int) (columns []string, results []map[string]any, truncated bool, err error) {
	query, err = validateReadOnlyQuery(query, "security violation")
	if err != nil {
		return nil, nil, false, err
	}
	conn, queryCtx, release, err := m.startOperation(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	discard := false
	defer func() { release(discard) }()
	if err := ctx.Err(); err != nil {
		return nil, nil, false, err
	}
	// Use ExecContext so the driver's context watcher also applies during rollback.
	if _, err := conn.ExecContext(queryCtx, "START TRANSACTION READ ONLY"); err != nil {
		discard = true
		return nil, nil, false, fmt.Errorf("begin read-only transaction: %w", err)
	}
	defer func() {
		if ctxErr := ctx.Err(); ctxErr != nil {
			discard = true
			if err == nil {
				err = ctxErr
			}
			return
		}
		if _, rollbackErr := conn.ExecContext(queryCtx, "ROLLBACK AND NO CHAIN NO RELEASE"); rollbackErr != nil {
			discard = true
			if err == nil {
				err = fmt.Errorf("roll back read-only transaction: %w", rollbackErr)
			}
		}
	}()
	return readSelect(queryCtx, conn, query, maxRows)
}

func (m *MySQLDriver) DescribeObject(ctx context.Context, schemaName, objectName string) (info any, err error) {
	query := `
		SELECT table_schema, column_name, data_type, character_maximum_length,
		       numeric_precision, numeric_scale, is_nullable, column_default,
		       column_key, extra
		FROM information_schema.columns
		WHERE table_schema = ?
		  AND table_name = ?
		ORDER BY ordinal_position`

	conn, queryCtx, release, err := m.startOperation(ctx)
	if err != nil {
		return nil, err
	}
	defer release(false)
	rows, err := conn.QueryContext(queryCtx, query, schemaName, objectName)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows, &err)

	var cols []map[string]any
	for rows.Next() {
		var tableSchema, colName, dataType, nullable, columnKey, extra string
		var charLen, numericPrecision, numericScale sql.NullInt64
		var columnDefault sql.NullString
		if err := rows.Scan(&tableSchema, &colName, &dataType, &charLen, &numericPrecision, &numericScale, &nullable, &columnDefault, &columnKey, &extra); err != nil {
			return nil, err
		}

		cols = append(cols, map[string]any{
			"TABLE_SCHEMA":             tableSchema,
			"COLUMN_NAME":              colName,
			"DATA_TYPE":                dataType,
			"CHARACTER_MAXIMUM_LENGTH": nullableInt(charLen),
			"NUMERIC_PRECISION":        nullableInt(numericPrecision),
			"NUMERIC_SCALE":            nullableInt(numericScale),
			"IS_NULLABLE":              nullable,
			"COLUMN_DEFAULT":           nullableString(columnDefault),
			"COLUMN_KEY":               columnKey,
			"EXTRA":                    extra,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return cols, nil
}

func (m *MySQLDriver) GetExecutionPlan(ctx context.Context, query string) (plan string, err error) {
	query, err = validateReadOnlyQuery(query, "explain plan")
	if err != nil {
		return "", err
	}

	conn, queryCtx, release, err := m.startOperation(ctx)
	if err != nil {
		return "", err
	}
	defer release(false)
	rows, err := conn.QueryContext(queryCtx, "EXPLAIN "+query)
	if err != nil {
		return "", err
	}
	defer closeRows(rows, &err)

	return formatRowsAsTSV(rows)
}

func (m *MySQLDriver) Close() error {
	return errors.Join(m.db.Close(), m.cancelPool.Close())
}

func nullableInt(v sql.NullInt64) any {
	if !v.Valid {
		return nil
	}
	return v.Int64
}

func nullableString(v sql.NullString) any {
	if !v.Valid {
		return nil
	}
	return v.String
}
