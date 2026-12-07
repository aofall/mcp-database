package impl

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"dm"

	"github.com/google/uuid"
)

const defaultDamengPort = 5236

var damengUpstream dm.DmDriver

type DamengDriver struct {
	db         *sql.DB
	cancelPool *sql.DB
}

type DamengConfig struct {
	User     string
	Password string
	Host     string
	Port     int
}

func NewDamengDriver(cfg DamengConfig) (*DamengDriver, error) {
	user := strings.TrimSpace(cfg.User)
	host := strings.TrimSpace(cfg.Host)
	port := cfg.Port
	if port == 0 {
		port = defaultDamengPort
	}

	if user == "" {
		return nil, fmt.Errorf("dameng user is required")
	}
	if host == "" {
		return nil, fmt.Errorf("dameng host is required")
	}
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("dameng port must be between 1 and 65535")
	}
	dsn := fmt.Sprintf("dm://%s:%s@%s", user, cfg.Password, net.JoinHostPort(host, strconv.Itoa(port)))
	connector, err := newDamengConnector(dsn, databaseStartupTimeout)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(connector)
	configurePool(db)

	ctx, cancel := context.WithTimeout(context.Background(), databaseStartupTimeout)
	defer cancel()
	if err := pingStartupDatabase(ctx, db); err != nil {
		return nil, err
	}
	cancelConnector, err := newDamengConnector(dsn, cancelStatementTimeout)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	cancelPool := sql.OpenDB(cancelConnector)
	configureCancellationPool(cancelPool)

	return &DamengDriver{db: db, cancelPool: cancelPool}, nil
}

type damengConnector struct {
	driver.Connector
	opening chan struct{}
	dial    *atomic.Pointer[damengDial]
	timeout time.Duration
}

type damengDial struct {
	ctx    context.Context
	socket *damengSocket
	stop   func() bool
}

type damengSocket struct {
	net.Conn
	failed atomic.Bool
}

type damengConnection struct {
	*dm.DmConnection
	socket *damengSocket
}

func newDamengConnector(dsn string, timeout time.Duration) (*damengConnector, error) {
	dialName := "mcp-database-" + uuid.NewString()
	// Bind each pooled connection to one socket and server session for cancellation.
	connector, err := damengUpstream.OpenConnector(dsn + "?dialName=" + dialName + "&doSwitch=0&rwSeparate=0")
	if err != nil {
		return nil, err
	}
	dial := new(atomic.Pointer[damengDial])
	dm.RegisterDialContext(dialName, func(_ context.Context, address string) (net.Conn, error) {
		attempt := dial.Load()
		if attempt == nil {
			return nil, errors.New("Dameng dial attempted outside connection setup")
		}
		return attempt.connect(address)
	})
	return &damengConnector{Connector: connector, opening: make(chan struct{}, 1), dial: dial, timeout: timeout}, nil
}

func (d *damengDial) connect(address string) (net.Conn, error) {
	if d.socket != nil {
		d.stop()
		_ = d.socket.Close()
		d.socket = nil
	}
	dialer := net.Dialer{KeepAlive: 2 * time.Second}
	conn, err := dialer.DialContext(d.ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	socket := &damengSocket{Conn: conn}
	d.socket = socket
	d.stop = context.AfterFunc(d.ctx, func() { _ = socket.Close() })
	return socket, nil
}

func (c *damengConnector) Connect(ctx context.Context) (driver.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	select {
	case c.opening <- struct{}{}:
		defer func() { <-c.opening }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// The driver's endpoint selector can pass context.Background() to the dial hook.
	attempt := &damengDial{ctx: ctx}
	c.dial.Store(attempt)
	defer c.dial.Store(nil)
	raw, err := c.Connector.Connect(context.WithoutCancel(ctx))
	if attempt.socket != nil {
		attempt.stop()
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	conn, _ := raw.(*dm.DmConnection)
	if err != nil || conn == nil || attempt.socket == nil {
		if attempt.socket != nil {
			_ = attempt.socket.Close()
		}
		if conn != nil {
			_ = conn.Close()
		}
		if err == nil {
			err = errors.New("Dameng connector did not provide a session and socket")
		}
		return nil, err
	}
	return &damengConnection{DmConnection: conn, socket: attempt.socket}, nil
}

func (s *damengSocket) Read(p []byte) (int, error) {
	n, err := s.Conn.Read(p)
	if err != nil {
		s.failed.Store(true)
	}
	return n, err
}

func (s *damengSocket) Write(p []byte) (int, error) {
	n, err := s.Conn.Write(p)
	if err != nil {
		s.failed.Store(true)
	}
	return n, err
}

func (s *damengSocket) Close() error {
	s.failed.Store(true)
	return s.Conn.Close()
}

func (c *damengConnection) IsValid() bool {
	return !c.socket.failed.Load()
}

func (c *damengConnection) ResetSession(ctx context.Context) error {
	if !c.IsValid() {
		return driver.ErrBadConn
	}
	return c.DmConnection.ResetSession(context.WithoutCancel(ctx))
}

func (c *damengConnection) Close() error {
	if !c.IsValid() {
		_ = c.socket.Close()
	}
	return c.DmConnection.Close()
}

func (c *damengConnection) Ping(ctx context.Context) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	stop := closeSocketOnCancel(ctx, c.socket)
	defer func() {
		if stopErr := stop(); stopErr != nil {
			err = stopErr
		}
	}()
	return c.DmConnection.Ping(context.WithoutCancel(ctx))
}

func (c *damengConnection) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// The adapter keeps cancellation active until the result set is closed.
	return c.DmConnection.QueryContext(context.WithoutCancel(ctx), query, args)
}

func (c *damengConnection) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	initialReadOnly := c.ReadOnly
	tx, err := c.DmConnection.BeginTx(context.WithoutCancel(ctx), opts)
	if err != nil || initialReadOnly || opts.ReadOnly {
		return tx, err
	}
	return &damengTx{Tx: tx, conn: c}, nil
}

func (c *damengConnection) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.DmConnection.ExecContext(context.WithoutCancel(ctx), query, args)
}

type damengTx struct {
	driver.Tx
	conn *damengConnection
}

func (tx *damengTx) Rollback() error {
	// SET TRANSACTION READ ONLY also sets the driver's session flag. This
	// transaction began without changing session mode, so rollback can clear
	// the transaction state without sending SP_SET_SESSION_READONLY(0).
	tx.conn.ReadOnly = false
	return tx.Tx.Rollback()
}

func damengSession(conn *sql.Conn) (id int64, socket net.Conn, err error) {
	err = conn.Raw(func(raw any) error {
		c := raw.(*damengConnection)
		id, socket = c.SessionID, c.socket
		return nil
	})
	return id, socket, err
}

func (d *DamengDriver) startOperation(ctx context.Context) (*sql.Conn, context.Context, func(discard bool), error) {
	conn, err := d.db.Conn(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	sessionID, socket, err := damengSession(conn)
	if err != nil {
		_ = conn.Close()
		return nil, nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = conn.Close()
		return nil, nil, nil, err
	}
	queryCtx, release := watchSessionCancellation(ctx, conn, "Dameng", func(cancelCtx context.Context) (string, error) {
		defer socket.Close()
		if sessionID <= 0 {
			return "identify_session", errCancelSessionUnavailable
		}
		return d.cancelStatement(cancelCtx, sessionID, socket.RemoteAddr())
	})
	return conn, queryCtx, release, nil
}

func (d *DamengDriver) cancelStatement(ctx context.Context, sessionID int64, address net.Addr) (string, error) {
	control, err := d.cancelPool.Conn(ctx)
	if err != nil {
		return "acquire_control_connection", err
	}
	defer control.Close()
	_, socket, err := damengSession(control)
	if err != nil {
		return "identify_backend", err
	}
	defer socket.Close()
	if socket.RemoteAddr().String() != address.String() {
		return "identify_backend", errCancelBackendMismatch
	}
	if err := ctx.Err(); err != nil {
		return "cancel_statement", err
	}
	stop := closeSocketOnCancel(ctx, socket)
	defer stop()
	_, err = control.ExecContext(ctx, "CALL SP_CANCEL_SESSION_OPERATION(?)", sessionID)
	if ctx.Err() != nil {
		return "cancel_statement", ctx.Err()
	}
	return "cancel_statement", err
}

func (d *DamengDriver) ExecuteSelect(ctx context.Context, query string, maxRows int) ([]string, []map[string]any, bool, error) {
	query, err := validateReadOnlyQuery(query, "security violation")
	if err != nil {
		return nil, nil, false, err
	}
	conn, queryCtx, release, err := d.startOperation(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	discard := false
	defer func() { release(discard) }()
	var opts sql.TxOptions
	if err := conn.Raw(func(raw any) error {
		physical := raw.(*damengConnection)
		opts.Isolation = sql.IsolationLevel(physical.IsoLevel)
		opts.ReadOnly = physical.ReadOnly
		return nil
	}); err != nil {
		return nil, nil, false, err
	}
	// The driver's rollback may reset session-wide read-only mode. A session
	// that started in that mode must not be returned to the pool after rollback.
	discard = opts.ReadOnly
	return readSelectInTransaction(ctx, queryCtx, conn, opts, setTransactionReadOnly, query, maxRows, func() { discard = true })
}

func (d *DamengDriver) DescribeObject(ctx context.Context, schemaName, objectName string) (info any, err error) {
	query := `
		SELECT owner, table_name, column_name, data_type, data_length,
		       data_precision, data_scale, nullable, data_default, column_id
		FROM all_tab_columns
		WHERE owner = :1
		  AND table_name = :2
		ORDER BY column_id`

	conn, queryCtx, release, err := d.startOperation(ctx)
	if err != nil {
		return nil, err
	}
	defer release(false)
	rows, err := conn.QueryContext(queryCtx, query, strings.ToUpper(schemaName), strings.ToUpper(objectName))
	if err != nil {
		return nil, err
	}
	defer closeRows(rows, &err)

	var cols []map[string]any
	for rows.Next() {
		var owner, tableName, columnName, dataType, nullable string
		var dataLength, dataPrecision, dataScale, columnID sql.NullInt64
		var dataDefault sql.NullString
		if err := rows.Scan(
			&owner,
			&tableName,
			&columnName,
			&dataType,
			&dataLength,
			&dataPrecision,
			&dataScale,
			&nullable,
			&dataDefault,
			&columnID,
		); err != nil {
			return nil, err
		}

		cols = append(cols, map[string]any{
			"OWNER":          owner,
			"TABLE_NAME":     tableName,
			"COLUMN_NAME":    columnName,
			"DATA_TYPE":      dataType,
			"DATA_LENGTH":    nullableInt(dataLength),
			"DATA_PRECISION": nullableInt(dataPrecision),
			"DATA_SCALE":     nullableInt(dataScale),
			"NULLABLE":       nullable,
			"DATA_DEFAULT":   nullableString(dataDefault),
			"COLUMN_ID":      nullableInt(columnID),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return cols, nil
}

func (d *DamengDriver) GetExecutionPlan(ctx context.Context, query string) (plan string, err error) {
	query, err = validateReadOnlyQuery(query, "explain plan")
	if err != nil {
		return "", err
	}

	conn, queryCtx, release, err := d.startOperation(ctx)
	if err != nil {
		return "", err
	}
	defer release(false)
	rows, err := conn.QueryContext(queryCtx, "EXPLAIN FOR "+query)
	if err != nil {
		return "", err
	}
	defer closeRows(rows, &err)

	return formatRowsAsTSV(rows)
}

func (d *DamengDriver) Close() error {
	return errors.Join(d.db.Close(), d.cancelPool.Close())
}
