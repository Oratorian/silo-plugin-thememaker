package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	siloRequestInterval = 125 * time.Millisecond
	siloMaxInterval     = 2 * time.Second
	siloMaxAttempts     = 4
	siloRetryWindow     = 2 * time.Minute
)

type siloRateLimitError struct {
	Attempts   int
	RetryAfter time.Duration
}

func (err *siloRateLimitError) Error() string {
	return fmt.Sprintf("Silo returned HTTP 429 (%d attempts). Try again in %s", err.Attempts, err.RetryAfter.Round(time.Millisecond))
}

// Pace a catalog walk below the standard Silo key rate. Slow subsequent
// requests if the server or its proxy enforces a tighter shared quota.
type siloRequestLimiter struct {
	mu          sync.Mutex
	interval    time.Duration
	nextRequest time.Time
}

func (l *siloRequestLimiter) do(ctx context.Context, send func() (*http.Response, error)) (*http.Response, error) {
	var retryDeadline time.Time
	for attempt := 1; ; attempt++ {
		if err := l.wait(ctx); err != nil {
			return nil, err
		}
		response, err := send()
		if err != nil || response.StatusCode != http.StatusTooManyRequests {
			return response, err
		}
		response.Body.Close()

		now := time.Now()
		if retryDeadline.IsZero() {
			retryDeadline = now.Add(siloRetryWindow)
			if deadline, ok := ctx.Deadline(); ok && deadline.Before(retryDeadline) {
				retryDeadline = deadline
			}
		}
		delay := time.Second << (attempt - 1)
		if retryAfter, ok := siloRetryAfter(response.Header.Get("Retry-After"), now); ok {
			delay = retryAfter
		}
		next := l.cooldown(now, delay)
		if attempt == siloMaxAttempts || !next.Before(retryDeadline) {
			return nil, &siloRateLimitError{Attempts: attempt, RetryAfter: next.Sub(now)}
		}
	}
}

func (l *siloRequestLimiter) wait(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		l.mu.Lock()
		now := time.Now()
		delay := l.nextRequest.Sub(now)
		if delay <= 0 {
			if l.interval == 0 {
				l.interval = siloRequestInterval
			}
			l.nextRequest = now.Add(l.interval)
			l.mu.Unlock()
			return nil
		}
		l.mu.Unlock()

		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
}

func (l *siloRequestLimiter) cooldown(now time.Time, retryAfter time.Duration) time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.interval = min(l.interval*2, siloMaxInterval)
	if next := now.Add(max(l.interval, retryAfter)); next.After(l.nextRequest) {
		l.nextRequest = next
	}
	return l.nextRequest
}

// Retry-After is either a delay in seconds or an HTTP date. A past date
// allows the ordinary request spacing to govern the next attempt.
func siloRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	seconds, err := strconv.ParseUint(value, 10, 64)
	if errors.Is(err, strconv.ErrRange) && strings.IndexFunc(value, func(c rune) bool { return c < '0' || c > '9' }) < 0 {
		return time.Duration(math.MaxInt64), true
	}
	if err == nil {
		if seconds > uint64(math.MaxInt64/int64(time.Second)) {
			return time.Duration(math.MaxInt64), true
		}
		return time.Duration(seconds) * time.Second, true
	}
	if retryAt, err := http.ParseTime(value); err == nil {
		return max(0, retryAt.Sub(now)), true
	}
	return 0, false
}
