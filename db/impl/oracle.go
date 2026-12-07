package impl

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"time"

	"github.com/google/uuid"
	goora "github.com/sijms/go-ora/v2"
)

const oracleBreakGracePeriod = 250 * time.Millisecond
const oraclePlanCleanupTimeout = 2 * time.Second

type OracleDriver struct {
	db *sql.DB
}

type OracleConfig struct {
	User        string
	Password    string
	Host        string
	Port        int
	ServiceName string
}

func NewOracleDriver(cfg OracleConfig) (*OracleDriver, error) {
	dsn := goora.BuildUrl(cfg.Host, cfg.Port, cfg.ServiceName, cfg.User, cfg.Password, nil)
	connector := goora.NewConnector(dsn).(*goora.OracleConnector)
	connector.Dialer(oracleDialer{Dialer: net.Dialer{Timeout: 60 * time.Second}})
	db := sql.OpenDB(oracleConnector{OracleConnector: connector})

	configurePool(db)

	ctx, cancel := context.WithTimeout(context.Background(), databaseStartupTimeout)
	defer cancel()
	if err := pingStartupDatabase(ctx, db); err != nil {
		return nil, err
	}

	return &OracleDriver{db: db}, nil
}

type oracleConnector struct{ *goora.OracleConnector }

type oracleConnection struct {
	*goora.Connection
	socket net.Conn
}

func (c *oracleConnection) Ping(ctx context.Context) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.socket == nil {
		return driver.ErrBadConn
	}
	stop := closeSocketOnCancel(ctx, c.socket)
	defer func() {
		if stopErr := stop(); stopErr != nil {
			err = stopErr
		} else if err != nil {
			_ = c.socket.Close()
		}
		if err != nil && !errors.Is(err, driver.ErrBadConn) {
			err = errors.Join(err, driver.ErrBadConn)
		}
	}()
	return c.Connection.Ping(context.WithoutCancel(ctx))
}

type oracleSocketKey struct{}

type oracleSocketCapture struct {
	socket net.Conn
	stop   func() bool
}

type oracleDialer struct{ net.Dialer }

func (d oracleDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	socket, err := d.Dialer.DialContext(ctx, network, address)
	if err == nil {
		if capture, ok := ctx.Value(oracleSocketKey{}).(*oracleSocketCapture); ok {
			if capture.stop != nil {
				capture.stop()
			}
			capture.socket = socket
			capture.stop = context.AfterFunc(ctx, func() { _ = socket.Close() })
		}
	}
	return socket, err
}

func (c oracleConnector) Connect(ctx context.Context) (driver.Conn, error) {
	var capture oracleSocketCapture
	conn, err := c.OracleConnector.Connect(context.WithValue(ctx, oracleSocketKey{}, &capture))
	stopped := capture.stop == nil || capture.stop()
	if ctxErr := ctx.Err(); ctxErr != nil {
		err = ctxErr
	} else if !stopped && err == nil {
		err = driver.ErrBadConn
	}
	if err != nil {
		if capture.socket != nil {
			_ = capture.socket.Close()
		}
		if conn != nil {
			_ = conn.Close()
		}
		return nil, err
	}
	return &oracleConnection{Connection: conn.(*goora.Connection), socket: capture.socket}, nil
}

func (o *OracleDriver) startOperation(ctx context.Context) (*sql.Conn, func(), error) {
	conn, err := o.db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	stop, err := watchOracleCancellation(ctx, conn)
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, func() {
		stop()
		_ = conn.Close()
	}, nil
}

func watchOracleCancellation(ctx context.Context, conn *sql.Conn) (func() error, error) {
	var socket net.Conn
	if err := conn.Raw(func(raw any) error {
		socket = raw.(*oracleConnection).socket
		return nil
	}); err != nil {
		return nil, err
	}

	finished := make(chan struct{})
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(interrupted)
		// Let go-ora send its protocol break, then unblock any pending fetch or close.
		timer := time.NewTimer(oracleBreakGracePeriod)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-finished:
		}
		if socket != nil {
			_ = socket.Close()
		}
	})
	return func() error {
		close(finished)
		stopped := stop()
		ctxErr := ctx.Err()
		if !stopped || ctxErr != nil {
			if socket != nil {
				_ = socket.Close()
			}
			if !stopped {
				<-interrupted
			}
			discardConnection(conn)
			if ctxErr == nil {
				return driver.ErrBadConn
			}
		}
		return ctxErr
	}, nil
}

// ExecuteSelect 1. SELECT且支持CTE查询 + 智能截断与分页
func (o *OracleDriver) ExecuteSelect(ctx context.Context, query string, maxRows int) (columns []string, results []map[string]any, truncated bool, err error) {
	query, err = validateReadOnlyQuery(query, "security violation")
	if err != nil {
		return nil, nil, false, err
	}
	conn, release, err := o.startOperation(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	defer release()
	var sessionUser string
	if err := conn.QueryRowContext(ctx, "SELECT SYS_CONTEXT('USERENV', 'SESSION_USER') FROM SYS.DUAL").Scan(&sessionUser); err != nil {
		return nil, nil, false, fmt.Errorf("check Oracle session user: %w", err)
	}
	if strings.EqualFold(sessionUser, "SYS") {
		return nil, nil, false, errors.New("Oracle does not enforce read-only transactions for SYS")
	}
	return readSelectInTransaction(ctx, ctx, conn, sql.TxOptions{}, setTransactionReadOnly, query, maxRows, func() { discardConnection(conn) })
}

// DescribeObject 2. DESCRIBE (支持普通表和视图)
func (o *OracleDriver) DescribeObject(ctx context.Context, schemaName, objectName string) (info any, err error) {
	upperSchema := strings.ToUpper(schemaName)
	upperName := strings.ToUpper(objectName)
	query := `
		SELECT owner, column_name, data_type, data_length, nullable
		FROM all_tab_columns 
		WHERE owner = :1
		  AND table_name = :2
		ORDER BY column_id`

	conn, release, err := o.startOperation(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := conn.QueryContext(ctx, query, upperSchema, upperName)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows, &err)

	var cols []map[string]any
	for rows.Next() {
		var owner, colName, dataType, nullable string
		var dataLen int
		if err := rows.Scan(&owner, &colName, &dataType, &dataLen, &nullable); err != nil {
			return nil, err
		}
		cols = append(cols, map[string]any{
			"OWNER":       owner,
			"COLUMN_NAME": colName,
			"DATA_TYPE":   dataType,
			"DATA_LENGTH": dataLen,
			"NULLABLE":    nullable,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return cols, nil
}

// GetExecutionPlan 3. EXPLAIN PLAN 获取执行计划
func (o *OracleDriver) GetExecutionPlan(ctx context.Context, query string) (string, error) {
	plan, cleanup, err := o.GetExecutionPlanWithCleanup(ctx, query)
	if cleanup != nil {
		defer cleanup()
	}
	return plan, err
}

// GetExecutionPlanWithCleanup completes the timed work before returning a session cleanup function.
// The caller must run the returned cleanup function when it is non-nil.
func (o *OracleDriver) GetExecutionPlanWithCleanup(ctx context.Context, query string) (plan string, cleanup func(), err error) {
	query, err = validateReadOnlyQuery(query, "explain plan")
	if err != nil {
		return "", nil, err
	}

	statementID := "mcp_" + strings.ReplaceAll(uuid.New().String(), "-", "")[:20]
	conn, err := o.db.Conn(ctx)
	if err != nil {
		return "", nil, err
	}
	stop, err := watchOracleCancellation(ctx, conn)
	if err != nil {
		_ = conn.Close()
		return "", nil, err
	}
	defer func() {
		if stopErr := stop(); stopErr != nil {
			if err == nil {
				plan, err = "", stopErr
			}
			cleanup = nil
		}
		if cleanup == nil {
			_ = conn.Close()
		}
	}()

	// 执行 Explain
	explainSql := fmt.Sprintf("EXPLAIN PLAN SET STATEMENT_ID = '%s' FOR %s", statementID, query)
	_, err = conn.ExecContext(ctx, explainSql)
	if err != nil {
		return "", nil, err
	}

	plan, err = readOracleExecutionPlan(ctx, conn, statementID)
	cleanup = func() {
		defer conn.Close()
		cleanupOraclePlan(ctx, conn, statementID)
	}
	return plan, cleanup, err
}

func readOracleExecutionPlan(ctx context.Context, conn *sql.Conn, statementID string) (plan string, err error) {
	// 获取格式化结果
	displaySql := `SELECT PLAN_TABLE_OUTPUT FROM TABLE(DBMS_XPLAN.DISPLAY('PLAN_TABLE', :1, 'TYPICAL'))`
	rows, err := conn.QueryContext(ctx, displaySql, statementID)
	if err != nil {
		return "", err
	}
	defer closeRows(rows, &err)

	var planBuilder strings.Builder
	for rows.Next() {
		var line sql.NullString
		if err := rows.Scan(&line); err != nil {
			return "", err
		}
		if line.Valid {
			planBuilder.WriteString(line.String + "\n")
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}

	return planBuilder.String(), nil
}

func cleanupOraclePlan(ctx context.Context, conn *sql.Conn, statementID string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), oraclePlanCleanupTimeout)
	defer cancel()
	stop, err := watchOracleCancellation(cleanupCtx, conn)
	if err != nil {
		log.Printf("Oracle execution plan cleanup failed %s", databaseFailureDetails(err))
		return
	}
	defer func() {
		if stopErr := stop(); stopErr != nil && err == nil {
			err = stopErr
		}
		if err != nil {
			log.Printf("Oracle execution plan cleanup failed %s", databaseFailureDetails(err))
		}
	}()
	_, err = conn.ExecContext(cleanupCtx, "DELETE FROM PLAN_TABLE WHERE STATEMENT_ID = :1", statementID)
}

func (o *OracleDriver) Close() error {
	return o.db.Close()
}
