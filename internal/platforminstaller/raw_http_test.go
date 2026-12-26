package platforminstaller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func retrySource(t *testing.T, handler http.HandlerFunc) Source {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return Source{
		RawURL: server.URL,
		rawRetry: &rawRetryPolicy{
			attempts:       4,
			requestTimeout: 2 * time.Second,
			totalTimeout:   5 * time.Second,
			initialDelay:   time.Millisecond,
		},
	}
}

func TestSourceManifestRetriesTransientHTTPFailures(t *testing.T) {
	for _, status := range []int{408, 429, 500, 502, 503, 504} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var calls atomic.Int32
			s := retrySource(t, func(w http.ResponseWriter, _ *http.Request) {
				if calls.Add(1) == 1 {
					w.WriteHeader(status)
					return
				}
				_, _ = fmt.Fprint(w, "image: x")
			})
			data, err := s.Manifest(context.Background(), "o/r", "main")
			if err != nil || string(data) != "image: x" || calls.Load() != 2 {
				t.Fatalf("data=%q, err=%v, calls=%d", data, err, calls.Load())
			}
		})
	}
}

func TestSourceManifestReportsPermanentAndExhaustedErrors(t *testing.T) {
	for _, tc := range []struct {
		status int
		calls  int32
	}{
		{http.StatusUnauthorized, 1},
		{http.StatusForbidden, 1},
		{http.StatusNotFound, 2}, // anonymous plus authenticated fallback
		{http.StatusServiceUnavailable, 4},
	} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			var calls atomic.Int32
			s := retrySource(t, func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
			})
			s.Token = "test-secret"
			_, err := s.Manifest(context.Background(), "o/r", "main")
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("HTTP %d", tc.status)) ||
				!strings.Contains(err.Error(), "/refs/heads/main/install-manifests.yaml") ||
				strings.Contains(err.Error(), "test-secret") || calls.Load() != tc.calls {
				t.Fatalf("err=%v, calls=%d", err, calls.Load())
			}
			if tc.status != http.StatusNotFound && strings.Contains(err.Error(), "is the branch pushed?") {
				t.Errorf("misleading branch hint: %v", err)
			}
			if tc.status == http.StatusServiceUnavailable && !strings.Contains(err.Error(), "4 attempt(s)") {
				t.Errorf("missing retry outcome: %v", err)
			}
		})
	}
}

func TestSourceManifestRetriesTruncatedResponse(t *testing.T) {
	var calls atomic.Int32
	s := retrySource(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Length", "100")
			_, _ = fmt.Fprint(w, "truncated")
			return
		}
		_, _ = fmt.Fprint(w, "image: x")
	})
	data, err := s.Manifest(context.Background(), "o/r", "main")
	if err != nil || string(data) != "image: x" || calls.Load() != 2 {
		t.Fatalf("data=%q, err=%v, calls=%d", data, err, calls.Load())
	}
}

func TestSourceManifestRetriesAuthenticatedFallback(t *testing.T) {
	var anon, auth atomic.Int32
	s := retrySource(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "":
			anon.Add(1)
			w.WriteHeader(http.StatusNotFound)
		case "token test-secret":
			if auth.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, "image: private")
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	})
	s.Token = "test-secret"
	data, err := s.Manifest(context.Background(), "o/r", "main")
	if err != nil || string(data) != "image: private" || anon.Load() != 1 || auth.Load() != 2 {
		t.Fatalf("data=%q, err=%v, anonymous=%d, authenticated=%d", data, err, anon.Load(), auth.Load())
	}
}

func TestSourceManifestHonorsRetryAfter(t *testing.T) {
	var calls atomic.Int32
	s := retrySource(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = fmt.Fprint(w, "image: x")
	})
	start := time.Now()
	_, err := s.Manifest(context.Background(), "o/r", "main")
	if err != nil || calls.Load() != 2 || time.Since(start) < time.Second {
		t.Fatalf("err=%v, calls=%d, elapsed=%v", err, calls.Load(), time.Since(start))
	}
}

func TestSourceManifestDoesNotRetryEarlierThanBudgetAllows(t *testing.T) {
	var calls atomic.Int32
	s := retrySource(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	_, err := s.Manifest(context.Background(), "o/r", "main")
	if err == nil || !strings.Contains(err.Error(), "HTTP 503") ||
		!strings.Contains(err.Error(), "remaining download budget") || calls.Load() != 1 {
		t.Fatalf("err=%v, calls=%d", err, calls.Load())
	}
}

func TestSourceManifestHonorsContextCancellation(t *testing.T) {
	var calls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := retrySource(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusServiceUnavailable)
		cancel()
	})
	_, err := s.Manifest(ctx, "o/r", "main")
	if !errors.Is(err, context.Canceled) || calls.Load() != 1 {
		t.Fatalf("err=%v, calls=%d", err, calls.Load())
	}
}

func TestSourceManifestRetriesRequestTimeout(t *testing.T) {
	var calls atomic.Int32
	s := retrySource(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			<-r.Context().Done()
			return
		}
		_, _ = fmt.Fprint(w, "image: x")
	})
	s.rawRetry.requestTimeout = 250 * time.Millisecond
	data, err := s.Manifest(context.Background(), "o/r", "main")
	if err != nil || string(data) != "image: x" || calls.Load() != 2 {
		t.Fatalf("data=%q, err=%v, calls=%d", data, err, calls.Load())
	}
}

func TestSourceManifestHonorsOverallDownloadTimeout(t *testing.T) {
	var calls atomic.Int32
	s := retrySource(t, func(_ http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		<-r.Context().Done()
	})
	s.rawRetry.totalTimeout = 250 * time.Millisecond
	_, err := s.Manifest(context.Background(), "o/r", "main")
	if !errors.Is(err, context.DeadlineExceeded) || calls.Load() != 1 {
		t.Fatalf("err=%v, calls=%d", err, calls.Load())
	}
}

func TestRetryAfterDelay(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"3", 3 * time.Second},
		{now.Add(time.Minute).Format(http.TimeFormat), time.Minute},
		{now.Add(-time.Minute).Format(http.TimeFormat), 0},
		{"invalid", 0},
		{"18446744073709551615", time.Duration(1<<63 - 1)},
		{"1844674407370955161500", time.Duration(1<<63 - 1)},
	} {
		if got := retryAfterDelay(tc.value, now); got != tc.want {
			t.Errorf("Retry-After %q: got %v, want %v", tc.value, got, tc.want)
		}
	}
}

func TestSourceAppsDoesNotFallBackAfterTemplateDownloadFailure(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var plainCalls atomic.Int32
			s := retrySource(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, ".yaml.tmpl") {
					w.WriteHeader(status)
					return
				}
				plainCalls.Add(1)
				_, _ = fmt.Fprint(w, "applications:\n  - name: argocd\n")
			})
			_, err := s.Apps(context.Background(), "o/r", "main", "kind", "kind")
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("HTTP %d", status)) ||
				!strings.Contains(err.Error(), "values-kind.yaml.tmpl") || plainCalls.Load() != 0 {
				t.Fatalf("err=%v, fallback calls=%d", err, plainCalls.Load())
			}
		})
	}
}

func TestSourceAppsDoesNotIgnoreDefaultValuesDownloadFailure(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusForbidden, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			s := retrySource(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "values-kubrix-default.yaml") {
					w.WriteHeader(status)
					return
				}
				_, _ = fmt.Fprint(w, "applicationMap: true\napplications:\n  argocd:\n    enabled: true\n")
			})
			_, err := s.Apps(context.Background(), "o/r", "main", "kind", "kind")
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("HTTP %d", status)) ||
				!strings.Contains(err.Error(), "values-kubrix-default.yaml") {
				t.Fatalf("err=%v", err)
			}
		})
	}
}

func TestSourceAppsRetriesTargetValuesAndDefaults(t *testing.T) {
	var profile, defaults atomic.Int32
	s := retrySource(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "values-kubrix-default.yaml") {
			if defaults.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, "applications:\n  argocd:\n    enabled: true\n")
			return
		}
		if profile.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprint(w, "applicationMap: true\napplications:\n  kargo:\n    enabled: true\n")
	})
	apps, err := s.Apps(context.Background(), "o/r", "main", "kind", "kind")
	if err != nil || strings.Join(apps, ",") != "argocd,kargo" || profile.Load() != 2 || defaults.Load() != 2 {
		t.Fatalf("apps=%v, err=%v, profile=%d, defaults=%d", apps, err, profile.Load(), defaults.Load())
	}
}
