package db

import (
	"context"
	"errors"
	"time"

	"mcp-database/db/impl"
)

// ExecutionTimeoutError reports that an operation exceeded an execution limit.
type ExecutionTimeoutError struct {
	Limit time.Duration
}

func (e *ExecutionTimeoutError) Error() string { return "database operation timed out" }

func (e *ExecutionTimeoutError) Unwrap() error { return context.DeadlineExceeded }

// ErrStatementCanceled indicates that the server canceled the statement for an unknown reason.
var ErrStatementCanceled = errors.New("database canceled the statement")

type executionTimeoutDriver struct {
	DBDriver
	timeout time.Duration
}

func (d *executionTimeoutDriver) ExecuteSelect(ctx context.Context, query string, maxRows int) ([]string, []map[string]any, bool, error) {
	ctx, cancel, timeoutErr := d.withTimeout(ctx)
	defer cancel()
	columns, rows, truncated, err := d.DBDriver.ExecuteSelect(ctx, query, maxRows)
	if err = executionError(ctx, err, timeoutErr); err != nil {
		return nil, nil, false, err
	}
	return columns, rows, truncated, nil
}

func (d *executionTimeoutDriver) DescribeObject(ctx context.Context, schemaName, objectName string) (any, error) {
	ctx, cancel, timeoutErr := d.withTimeout(ctx)
	defer cancel()
	info, err := d.DBDriver.DescribeObject(ctx, schemaName, objectName)
	if err = executionError(ctx, err, timeoutErr); err != nil {
		return nil, err
	}
	return info, nil
}

func (d *executionTimeoutDriver) GetExecutionPlan(ctx context.Context, query string) (string, error) {
	ctx, cancel, timeoutErr := d.withTimeout(ctx)
	defer cancel()
	if oracle, ok := d.DBDriver.(*impl.OracleDriver); ok {
		plan, cleanup, err := oracle.GetExecutionPlanWithCleanup(ctx, query)
		if cleanup != nil {
			defer cleanup()
		}
		if err != nil {
			return "", executionError(ctx, err, timeoutErr)
		}
		return plan, nil
	}
	plan, err := d.DBDriver.GetExecutionPlan(ctx, query)
	if err = executionError(ctx, err, timeoutErr); err != nil {
		return "", err
	}
	return plan, nil
}

func (d *executionTimeoutDriver) withTimeout(parent context.Context) (context.Context, context.CancelFunc, *ExecutionTimeoutError) {
	timeoutErr := &ExecutionTimeoutError{Limit: d.timeout}
	ctx, cancel := context.WithTimeoutCause(parent, d.timeout, timeoutErr)
	return ctx, cancel, timeoutErr
}

func executionError(ctx context.Context, err error, timeoutErr *ExecutionTimeoutError) error {
	if ctx.Err() != nil {
		if errors.Is(context.Cause(ctx), timeoutErr) {
			return timeoutErr
		}
		return ctx.Err()
	}
	if impl.IsStatementTimeout(err) {
		return timeoutErr
	}
	if impl.IsStatementCanceled(err) {
		return ErrStatementCanceled
	}
	return err
}
