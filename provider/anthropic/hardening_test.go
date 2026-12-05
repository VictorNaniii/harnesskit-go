package anthropic

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VictorNaniii/harnesskit-go/model"
)

const (
	hkTextFrame = "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n"
	hkStopFrame = "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
)

func flush(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// After message_stop the client must stop reading; a server (or proxy) that
// keeps the connection open must not turn a completed turn into an error.
func TestStreamStopsReadingAfterMessageStop(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, hkTextFrame+hkStopFrame)
		flush(w)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()

	client := New("sk-test", func(c *Config) {
		c.BaseURL = srv.URL
		c.StreamIdleTimeout = 50 * time.Millisecond
		c.MaxRetries = -1
	})
	resp, err := model.Collect(context.Background(), client, &model.Request{Model: "claude"})
	if err != nil {
		t.Fatalf("expected success after message_stop, got %v", err)
	}
	if resp.StopReason != model.StopEndTurn || resp.Message.Parts[0].Text != "hi" {
		t.Fatalf("unexpected response: %+v", resp)
	}
}

// The idle watchdog must measure time spent waiting on the network, not time
// the consumer spends between pulling events.
func TestIdleTimeoutExcludesConsumerTime(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, hkTextFrame)
		flush(w)
		time.Sleep(60 * time.Millisecond)
		_, _ = io.WriteString(w, hkTextFrame+hkStopFrame)
		flush(w)
	}))
	defer srv.Close()

	client := New("sk-test", func(c *Config) {
		c.BaseURL = srv.URL
		c.StreamIdleTimeout = 100 * time.Millisecond
		c.MaxRetries = -1
	})
	var texts int
	var done bool
	for ev, err := range client.Stream(context.Background(), &model.Request{Model: "claude"}) {
		if err != nil {
			t.Fatalf("slow consumer must not trigger idle timeout: %v", err)
		}
		switch ev.Kind {
		case model.EventTextDelta:
			texts++
			if texts == 1 {
				time.Sleep(300 * time.Millisecond)
			}
		case model.EventDone:
			done = true
		}
	}
	if texts != 2 || !done {
		t.Fatalf("expected 2 text deltas and done, got texts=%d done=%v", texts, done)
	}
}

// A stream that ends cleanly before message_stop (or before any stop_reason)
// is truncated and must surface an error instead of a partial success.
func TestTruncatedStreamIsError(t *testing.T) {
	for name, body := range map[string]string{
		"empty":          "",
		"mid_text":       hkTextFrame,
		"after_msgstart": "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":5}}}\n\n" + hkTextFrame,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, body)
			}))
			defer srv.Close()
			client := New("sk-test", func(c *Config) { c.BaseURL = srv.URL; c.MaxRetries = -1 })
			_, err := model.Collect(context.Background(), client, &model.Request{Model: "claude"})
			apiErr, ok := errors.AsType[*model.APIError](err)
			if !ok || apiErr.Code != "stream_truncated" || !model.IsRetryable(err) {
				t.Fatalf("expected retryable stream_truncated error, got %v", err)
			}
		})
	}
}

// Server-provided Retry-After values beyond the client's cap must not park
// the caller for hours; the client gives up and surfaces the delay instead.
func TestRetryAfterBeyondCapFailsFast(t *testing.T) {
	for _, ra := range []string{"3600", "99999999999999", time.Now().Add(2 * time.Hour).UTC().Format(http.TimeFormat)} {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.Header().Set("Retry-After", ra)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"type":"rate_limit_error","message":"slow down"}}`)
		}))
		client := New("sk-test", func(c *Config) { c.BaseURL = srv.URL; c.MaxRetries = 2 })
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		start := time.Now()
		_, err := model.Collect(ctx, client, &model.Request{Model: "claude"})
		cancel()
		srv.Close()
		apiErr, ok := errors.AsType[*model.APIError](err)
		if !ok || apiErr.StatusCode != 429 || apiErr.RetryAfter <= time.Minute {
			t.Fatalf("Retry-After=%q: expected 429 APIError with RetryAfter preserved, got %v", ra, err)
		}
		if attempts.Load() != 1 || time.Since(start) > time.Second {
			t.Fatalf("Retry-After=%q: expected fail-fast, attempts=%d elapsed=%v", ra, attempts.Load(), time.Since(start))
		}
	}
}

func TestCancelDuringBackoffAndMidStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	client := New("sk-test", func(c *Config) { c.BaseURL = srv.URL; c.MaxRetries = 3 })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := model.Collect(ctx, client, &model.Request{Model: "claude"})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatalf("expected prompt DeadlineExceeded during backoff, got %v after %v", err, time.Since(start))
	}

	closed := make(chan struct{})
	streamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, hkTextFrame)
		flush(w)
		<-r.Context().Done()
		close(closed)
	}))
	defer streamSrv.Close()
	streamClient := New("sk-test", func(c *Config) { c.BaseURL = streamSrv.URL })
	sctx, scancel := context.WithCancel(context.Background())
	defer scancel()
	var gotErr error
	for ev, err := range streamClient.Stream(sctx, &model.Request{Model: "claude"}) {
		if err != nil {
			gotErr = err
			continue
		}
		if ev.Kind == model.EventTextDelta {
			scancel()
		}
	}
	if !errors.Is(gotErr, context.Canceled) {
		t.Fatalf("expected context.Canceled mid-stream, got %v", gotErr)
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("server did not observe connection close after cancel")
	}
}

func TestVeryLongSSELineAndRetryAfterDate(t *testing.T) {
	big := strings.Repeat("x", 1<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\""+big+"\"}}\n\n"+hkStopFrame)
	}))
	defer srv.Close()
	client := New("sk-test", func(c *Config) { c.BaseURL = srv.URL })
	resp, err := model.Collect(context.Background(), client, &model.Request{Model: "claude"})
	if err != nil || len(resp.Message.Parts[0].Text) != len(big) {
		t.Fatalf("long line failed: err=%v", err)
	}

	d := parseRetryAfter(time.Now().Add(10 * time.Second).UTC().Format(http.TimeFormat))
	if d < 8*time.Second || d > 11*time.Second {
		t.Fatalf("HTTP-date Retry-After parsed to %v", d)
	}
	if parseRetryAfter("-5") != 0 || parseRetryAfter("soon") != 0 || parseRetryAfter("7") != 7*time.Second {
		t.Fatal("unexpected Retry-After parsing")
	}
}

// API keys must never appear in surfaced error strings, including transport
// failures that embed the request URL.
func TestAPIKeyNotLeakedInErrors(t *testing.T) {
	const key = "sk-ant-SECRET-123"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	url := srv.URL
	srv.Close()
	client := New(key, func(c *Config) { c.BaseURL = url; c.MaxRetries = -1 })
	_, err := model.Collect(context.Background(), client, &model.Request{Model: "claude"})
	if err == nil || strings.Contains(err.Error(), key) {
		t.Fatalf("expected transport error without key, got %v", err)
	}
}
