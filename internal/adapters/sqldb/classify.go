package sqldb

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"strings"
	"syscall"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/xiidea/eztl/internal/domain"
)

// Classify wraps a database error as domain.Retryable or domain.Permanent.
// Transient: connection loss, serialization failures, deadlocks, resource
// exhaustion, lock timeouts, SQLITE_BUSY. Everything else (syntax, missing
// relation, constraint violation, type mismatch) fails fast.
func Classify(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	var re *domain.RetryableError
	var pe *domain.PermanentError
	if errors.As(err, &re) || errors.As(err, &pe) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		// A per-statement timeout; the retry loop stops if the parent is done.
		return domain.Retryable(err, 0)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		if retryablePGCode(pgErr.Code) {
			return domain.Retryable(err, 0)
		}
		return domain.Permanent(err)
	}
	var netErr net.Error
	if errors.Is(err, driver.ErrBadConn) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.As(err, &netErr) {
		return domain.Retryable(err, 0)
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"sqlite_busy", "database is locked", "sqlite_locked", "connection refused", "connection reset", "broken pipe", "too many connections"} {
		if strings.Contains(msg, s) {
			return domain.Retryable(err, 0)
		}
	}
	return domain.Permanent(err)
}

func retryablePGCode(code string) bool {
	switch code {
	case "40001", // serialization_failure
		"40P01",                   // deadlock_detected
		"55P03",                   // lock_not_available
		"57014",                   // query_canceled (statement_timeout)
		"57P01", "57P02", "57P03": // admin/crash shutdown, cannot connect now
		return true
	}
	if len(code) >= 2 {
		switch code[:2] {
		case "08", // connection exception
			"53", // insufficient resources (too many connections, disk full)
			"58": // system error
			return true
		}
	}
	return false
}
