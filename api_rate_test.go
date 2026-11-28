package main

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestSiloRequestLimiterRetriesAndCapsHTTP429(t *testing.T) {
	for _, test := range []struct {
		name      string
		statuses  []int
		wantError bool
	}{
		{"recovers after throttling", []int{429, 429, 200}, false},
		{"stops after the retry budget", []int{429, 429, 429, 429}, true},
		{"does not retry unauthorized requests", []int{401}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			limiter := siloRequestLimiter{interval: time.Nanosecond}
			attempts := 0
			response, err := limiter.do(t.Context(), func() (*http.Response, error) {
				if attempts >= len(test.statuses) {
					t.Fatal("sent an unexpected request")
				}
				status := test.statuses[attempts]
				attempts++
				return &http.Response{StatusCode: status, Header: http.Header{"Retry-After": {"0"}}, Body: http.NoBody}, nil
			})
			if attempts != len(test.statuses) {
				t.Fatalf("made %d attempts, expected %d", attempts, len(test.statuses))
			}
			if test.wantError {
				var limited *siloRateLimitError
				if !errors.As(err, &limited) || limited.Attempts != attempts || response != nil {
					t.Fatalf("response = %v, error = %v, want exhausted 429", response, err)
				}
				return
			}
			if err != nil || response.StatusCode != test.statuses[len(test.statuses)-1] {
				t.Fatalf("unexpected response %v, error %v", response, err)
			}
		})
	}
}

func TestSiloRequestLimiterRespectsLongRetryAfterAndCancellation(t *testing.T) {
	limiter := siloRequestLimiter{}
	attempts := 0
	_, err := limiter.do(t.Context(), func() (*http.Response, error) {
		attempts++
		return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"300"}}, Body: io.NopCloser(strings.NewReader("limited"))}, nil
	})
	var limited *siloRateLimitError
	if !errors.As(err, &limited) || limited.RetryAfter != 5*time.Minute || attempts != 1 {
		t.Fatalf("attempts = %d, error = %v, want deferred 429 with five-minute delay", attempts, err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	_, err = limiter.do(ctx, func() (*http.Response, error) {
		t.Fatal("a new request ignored the shared cooldown")
		return nil, nil
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want context deadline", err)
	}
}

func TestSiloRetryAfter(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		value string
		want  time.Duration
		valid bool
	}{
		{" 3 ", 3 * time.Second, true},
		{"0", 0, true},
		{now.Add(10 * time.Second).Format(http.TimeFormat), 10 * time.Second, true},
		{now.Add(-time.Second).Format(http.TimeFormat), 0, true},
		{"-1", 0, false},
		{"", 0, false},
		{"999999999999999999999999999999", time.Duration(math.MaxInt64), true},
	} {
		if got, valid := siloRetryAfter(test.value, now); got != test.want || valid != test.valid {
			t.Errorf("siloRetryAfter(%q) = %s, %t, want %s, %t", test.value, got, valid, test.want, test.valid)
		}
	}
}
