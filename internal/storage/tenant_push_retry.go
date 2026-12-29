package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"syscall"
	"time"

	"github.com/lib/pq"
)

const tenantPushDBRetryBudget = time.Minute

func RetryTenantPushDB(ctx context.Context, operation func(context.Context) error) error {
	return retryTenantPushDBWithin(ctx, tenantPushDBRetryBudget, operation, retryableTenantPushDBError)
}

func retryTenantPushDBWithin(ctx context.Context, budget time.Duration, operation func(context.Context) error, shouldRetry func(error) bool) error {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	return retryTenantPushDB(ctx, operation, shouldRetry)
}

func RetryTenantPushReservation(ctx context.Context, operation func(context.Context) error) error {
	return retryTenantPushDBWithin(ctx, tenantPushDBRetryBudget, operation, retryableTenantPushWriteError)
}

func RetryTenantPushClaimOrOutcome(ctx context.Context, operation func(context.Context) error) error {
	return retryTenantPushDB(ctx, func(ctx context.Context) error {
		attemptCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		return operation(attemptCtx)
	}, retryableTenantPushWriteError)
}

func retryTenantPushDB(ctx context.Context, operation func(context.Context) error, shouldRetry func(error) bool) error {
	for delay := 50 * time.Millisecond; ; delay = min(2*delay, time.Second) {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := operation(ctx)
		if !shouldRetry(err) {
			return err
		}
		timer := time.NewTimer(delay/2 + rand.N(delay/2))
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
}

func retryableTenantPushDBError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, driver.ErrBadConn) ||
		errors.Is(err, sql.ErrConnDone) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	var dbErr *pq.Error
	if errors.As(err, &dbErr) {
		switch dbErr.Code.Class() {
		case "08", "40", "53":
			return true
		}
		switch dbErr.Code {
		case "55P03", "57014", "57P01", "57P02", "57P03":
			return true
		}
		return false
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return !dnsErr.IsNotFound && (dnsErr.IsTemporary || dnsErr.IsTimeout)
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func retryableTenantPushWriteError(err error) bool {
	if err == nil || errors.Is(err, ErrTenantPushRecipientStale) ||
		errors.Is(err, ErrInvalidTenantResource) {
		return false
	}
	var dbErr *pq.Error
	if errors.As(err, &dbErr) {
		switch dbErr.Code.Class() {
		case "08", "40", "53", "55", "57":
			return true
		default:
			return false
		}
	}
	return true
}
