package impl

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"strconv"
	"strings"

	_ "dm"
)

const defaultDamengPort = 5236

type DamengDriver struct {
	db *sql.DB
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
	db, err := sql.Open("dm", dsn)
	if err != nil {
		return nil, err
	}
	configurePool(db)

	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, err
	}

	return &DamengDriver{db: db}, nil
}

func (d *DamengDriver) ExecuteSelect(ctx context.Context, query string, maxRows int) ([]string, []map[string]any, bool, error) {
	return executeSelect(ctx, d.db, query, maxRows)
}

func (d *DamengDriver) DescribeObject(ctx context.Context, schemaName, objectName string) (info any, err error) {
	query := `
		SELECT owner, table_name, column_name, data_type, data_length,
		       data_precision, data_scale, nullable, data_default, column_id
		FROM all_tab_columns
		WHERE owner = :1
		  AND table_name = :2
		ORDER BY column_id`

	rows, err := d.db.QueryContext(ctx, query, strings.ToUpper(schemaName), strings.ToUpper(objectName))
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

	rows, err := d.db.QueryContext(ctx, "EXPLAIN FOR "+query)
	if err != nil {
		return "", err
	}
	defer closeRows(rows, &err)

	return formatRowsAsTSV(rows)
}

func (d *DamengDriver) Close() error {
	return d.db.Close()
}
