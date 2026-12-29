package providerhttp

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mithileshchellappan/pushboy/internal/model"
)

var ObserveResponse func(time.Duration)

func Attempt(client *http.Client, req *http.Request, admit model.ProviderAdmission) (*http.Response, bool, error) {
	var connecting, connected atomic.Bool
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		GetConn: func(string) { connecting.Store(true) },
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	}))
	req.GetBody = nil
	oneShot := *client
	oneShot.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if err := admit.Check(req.Context()); err != nil {
		return nil, false, err
	}
	var started time.Time
	if ObserveResponse != nil {
		started = time.Now()
	}
	response, err := oneShot.Do(req)
	if err == nil {
		if ObserveResponse != nil {
			ObserveResponse(time.Since(started))
		}
		return response, false, nil
	}
	var dialErr *net.OpError
	if !connected.Load() {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, false, model.ErrProviderUnavailable
		}
		if errors.As(err, &dialErr) && dialErr.Op == "dial" {
			return nil, true, model.ErrProviderUnavailable
		}
		if connecting.Load() {
			return nil, false, model.ErrProviderUnavailable
		}
	}
	return nil, false, model.ErrProviderOutcomeUnknown
}

func ReadResponseBody(body io.ReadCloser) []byte {
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	_ = body.Close()
	if err != nil || len(data) > limit {
		return nil
	}
	return data
}

func IsTransientRefusal(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusInternalServerError ||
		status == http.StatusServiceUnavailable
}

func RetryAfter(response *http.Response, now time.Time) time.Time {
	header := strings.TrimSpace(response.Header.Get("Retry-After"))
	if seconds, err := strconv.ParseUint(header, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		delay := time.Duration(min(seconds, math.MaxInt64/uint64(time.Second))) * time.Second
		return now.Add(delay)
	}
	if retryAt, err := http.ParseTime(header); err == nil && !retryAt.Before(now) {
		return retryAt
	}
	return time.Time{}
}
