package platforminstaller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"syscall"
	"time"
)

type rawRetryPolicy struct {
	attempts       int
	requestTimeout time.Duration
	totalTimeout   time.Duration
	initialDelay   time.Duration
}

var defaultRawRetry = rawRetryPolicy{
	attempts:       4,
	requestTimeout: 10 * time.Second,
	totalTimeout:   45 * time.Second,
	initialDelay:   500 * time.Millisecond,
}

// fetch tries anonymously first: raw.githubusercontent.com answers 404 for public repos
// when sent a token that cannot see them (e.g. a fine-grained PAT scoped to another org).
// The token is only used as a fallback for private forks. Both phases share one time budget.
// Only HTTP 200 and 404 are returned without an error; all other responses must not be
// interpreted as missing documents.
func (s Source) fetch(ctx context.Context, repo, ref, path string) ([]byte, int, error) {
	policy := defaultRawRetry
	if s.rawRetry != nil {
		policy = *s.rawRetry
	}
	ctx, cancel := context.WithTimeout(ctx, policy.totalTimeout)
	defer cancel()

	url := s.rawURL(repo, ref, path)
	data, status, err := fetchRaw(ctx, url, "", policy)
	if err == nil && status == http.StatusNotFound && s.Token != "" {
		data, status, err = fetchRaw(ctx, url, s.Token, policy)
	}
	return data, status, err
}

// fetchRaw retries safe GETs only, never the installation. Each attempt has its own
// timeout; Retry-After must fit within the shared deadline, otherwise fail without
// retrying earlier than the server requested.
func fetchRaw(ctx context.Context, url, token string, policy rawRetryPolicy) ([]byte, int, error) {
	var lastErr error
	var status int
	for attempt := 1; attempt <= policy.attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			if lastErr != nil {
				return nil, status, fmt.Errorf("%w: %w", lastErr, err)
			}
			return nil, 0, fmt.Errorf("fetching %s: %w", url, err)
		}
		attemptCtx, cancel := context.WithTimeout(ctx, policy.requestTimeout)
		data, code, retryAfter, err := getRaw(attemptCtx, url, token)
		cancel()
		status = code
		if err == nil && (status == http.StatusOK || status == http.StatusNotFound) {
			return data, status, nil
		}

		retry := retryableStatus(status)
		if err != nil {
			retry = retryableNetworkError(err)
			lastErr = fmt.Errorf("fetching %s after %d attempt(s): %w", url, attempt, err)
		} else {
			lastErr = fmt.Errorf("fetching %s: HTTP %d after %d attempt(s)", url, status, attempt)
		}
		if err := ctx.Err(); err != nil {
			return nil, status, fmt.Errorf("%w: %w", lastErr, err)
		}
		if !retry || attempt == policy.attempts {
			return nil, status, lastErr
		}

		delay := policy.initialDelay << (attempt - 1)
		// Jitter between half and all of the exponential delay to avoid synchronized retries.
		if half := delay / 2; half > 0 {
			delay = half + time.Duration(rand.Int64N(int64(half)))
		}
		if after := retryAfterDelay(retryAfter, time.Now()); after > delay {
			delay = after
		}
		if deadline, ok := ctx.Deadline(); ok && delay >= time.Until(deadline) {
			return nil, status, fmt.Errorf("%w: retry delay exceeds remaining download budget", lastErr)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, status, fmt.Errorf("%w: %w", lastErr, ctx.Err())
		case <-timer.C:
		}
	}
	return nil, status, lastErr
}

func retryableStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func retryableNetworkError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ETIMEDOUT) {
		return true
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return dns.IsTimeout || dns.IsTemporary
	}
	var networkErr net.Error
	return errors.As(err, &networkErr) && networkErr.Timeout()
}

// retryAfterDelay handles both RFC HTTP-date and delta-seconds. An excessively
// large delta saturates so the caller can reject it rather than overflow.
func retryAfterDelay(value string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		const maxDuration = time.Duration(1<<63 - 1)
		if err != nil || seconds > uint64(maxDuration/time.Second) {
			return maxDuration
		}
		return time.Duration(seconds) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil {
		return max(0, date.Sub(now))
	}
	return 0
}

func getRaw(ctx context.Context, url, token string) ([]byte, int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, "", err
	}
	if token != "" {
		req.Header.Set("Authorization", "token "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, resp.Header.Get("Retry-After"), nil
	}
	data, err := io.ReadAll(resp.Body)
	return data, resp.StatusCode, resp.Header.Get("Retry-After"), err
}
