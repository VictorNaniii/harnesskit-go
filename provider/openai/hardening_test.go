package openai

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

type hkWire struct {
	name    string
	api     WireAPI
	text    string
	stop    string
	bigText func(string) string
}

var hkWires = []hkWire{
	{
		name: "responses",
		api:  APIResponses,
		text: "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n",
		stop: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":3,\"output_tokens\":2}}}\n\n",
		bigText: func(s string) string {
			return "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"" + s + "\"}\n\n"
		},
	},
	{
		name: "chat",
		api:  APIChatCompletions,
		text: "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n",
		stop: "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
			"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2}}\n\n" +
			"data: [DONE]\n\n",
		bigText: func(s string) string {
			return "data: {\"choices\":[{\"delta\":{\"content\":\"" + s + "\"}}]}\n\n"
		},
	},
}

func flush(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func hkClient(url string, api WireAPI, opts ...func(*Config)) *Client {
	return New("sk-oa", append([]func(*Config){func(c *Config) {
		c.BaseURL = url
		c.WireAPI = api
	}}, opts...)...)
}

// After the terminal event ([DONE] / response.completed) the client must stop
// reading; a connection held open afterwards must not produce an error.
func TestStreamStopsReadingAfterTerminalEvent(t *testing.T) {
	for _, wire := range hkWires {
		t.Run(wire.name, func(t *testing.T) {
			release := make(chan struct{})
			defer close(release)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, wire.text+wire.stop)
				flush(w)
				select {
				case <-r.Context().Done():
				case <-release:
				}
			}))
			defer srv.Close()
			client := hkClient(srv.URL, wire.api, func(c *Config) {
				c.StreamIdleTimeout = 50 * time.Millisecond
				c.MaxRetries = -1
			})
			resp, err := model.Collect(context.Background(), client, &model.Request{Model: "gpt-5"})
			if err != nil {
				t.Fatalf("expected success after terminal event, got %v", err)
			}
			if resp.StopReason != model.StopEndTurn || resp.Message.Parts[0].Text != "hi" {
				t.Fatalf("unexpected response: %+v", resp)
			}
		})
	}
}

func TestIdleTimeoutExcludesConsumerTime(t *testing.T) {
	for _, wire := range hkWires {
		t.Run(wire.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, wire.text)
				flush(w)
				time.Sleep(60 * time.Millisecond)
				_, _ = io.WriteString(w, wire.text+wire.stop)
				flush(w)
			}))
			defer srv.Close()
			client := hkClient(srv.URL, wire.api, func(c *Config) {
				c.StreamIdleTimeout = 100 * time.Millisecond
				c.MaxRetries = -1
			})
			var texts int
			var done bool
			for ev, err := range client.Stream(context.Background(), &model.Request{Model: "gpt-5"}) {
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
		})
	}
}

// A stream that ends cleanly before its terminal event is truncated and must
// surface an error instead of a partial success.
func TestTruncatedStreamIsError(t *testing.T) {
	for _, wire := range hkWires {
		for name, body := range map[string]string{"empty": "", "mid_text": wire.text} {
			t.Run(wire.name+"/"+name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, body)
				}))
				defer srv.Close()
				client := hkClient(srv.URL, wire.api, func(c *Config) { c.MaxRetries = -1 })
				_, err := model.Collect(context.Background(), client, &model.Request{Model: "gpt-5"})
				apiErr, ok := errors.AsType[*model.APIError](err)
				if !ok || apiErr.Code != "stream_truncated" || !model.IsRetryable(err) {
					t.Fatalf("expected retryable stream_truncated error, got %v", err)
				}
			})
		}
	}

	// Chat-compatible servers that omit [DONE] but send finish_reason are
	// complete and must still succeed.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, hkWires[1].text+"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
	}))
	defer srv.Close()
	resp, err := model.Collect(context.Background(), hkClient(srv.URL, APIChatCompletions), &model.Request{Model: "gpt-5"})
	if err != nil || resp.StopReason != model.StopEndTurn {
		t.Fatalf("finish_reason without [DONE] should succeed: resp=%+v err=%v", resp, err)
	}
}

// OpenAI reports reasoning tokens as a subset of output/completion tokens;
// model.Usage keeps them disjoint (budget.EstimateCost bills both fields), so
// OutputTokens must exclude reasoning tokens.
func TestReasoningTokensNotDoubleCounted(t *testing.T) {
	frames := map[WireAPI]string{
		APIResponses: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":10,\"output_tokens\":50,\"output_tokens_details\":{\"reasoning_tokens\":30}}}}\n\n",
		APIChatCompletions: "data: {\"choices\":[{\"delta\":{\"content\":\"x\"},\"finish_reason\":\"stop\"}]}\n\n" +
			"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":50,\"completion_tokens_details\":{\"reasoning_tokens\":30}}}\n\ndata: [DONE]\n\n",
	}
	for api, body := range frames {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, body)
		}))
		resp, err := model.Collect(context.Background(), hkClient(srv.URL, api), &model.Request{Model: "gpt-5"})
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.Usage.OutputTokens != 20 || resp.Usage.ReasoningTokens != 30 {
			t.Fatalf("wire %d: expected output=20 reasoning=30, got %+v", api, resp.Usage)
		}
	}
}

func TestRetryAfterBeyondCapFailsFast(t *testing.T) {
	for _, ra := range []string{"3600", "99999999999999", time.Now().Add(2 * time.Hour).UTC().Format(http.TimeFormat)} {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.Header().Set("Retry-After", ra)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"code":"rate_limit_exceeded","message":"busy"}}`)
		}))
		client := hkClient(srv.URL, APIResponses, func(c *Config) { c.MaxRetries = 2 })
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		start := time.Now()
		_, err := model.Collect(ctx, client, &model.Request{Model: "gpt-5"})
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
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := model.Collect(ctx, hkClient(srv.URL, APIResponses, func(c *Config) { c.MaxRetries = 3 }), &model.Request{Model: "gpt-5"})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatalf("expected prompt DeadlineExceeded during backoff, got %v after %v", err, time.Since(start))
	}

	for _, wire := range hkWires {
		t.Run(wire.name, func(t *testing.T) {
			closed := make(chan struct{})
			streamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, wire.text)
				flush(w)
				<-r.Context().Done()
				close(closed)
			}))
			defer streamSrv.Close()
			sctx, scancel := context.WithCancel(context.Background())
			defer scancel()
			var gotErr error
			for ev, err := range hkClient(streamSrv.URL, wire.api).Stream(sctx, &model.Request{Model: "gpt-5"}) {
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
		})
	}
}

func TestVeryLongSSELineAndRetryAfterDate(t *testing.T) {
	big := strings.Repeat("x", 1<<20)
	for _, wire := range hkWires {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, wire.bigText(big)+wire.stop)
		}))
		resp, err := model.Collect(context.Background(), hkClient(srv.URL, wire.api), &model.Request{Model: "gpt-5"})
		srv.Close()
		if err != nil || len(resp.Message.Parts[0].Text) != len(big) {
			t.Fatalf("%s: long line failed: err=%v", wire.name, err)
		}
	}

	d := parseRetryAfter(time.Now().Add(10 * time.Second).UTC().Format(http.TimeFormat))
	if d < 8*time.Second || d > 11*time.Second {
		t.Fatalf("HTTP-date Retry-After parsed to %v", d)
	}
	if parseRetryAfter("-5") != 0 || parseRetryAfter("soon") != 0 || parseRetryAfter("7") != 7*time.Second {
		t.Fatal("unexpected Retry-After parsing")
	}
}

func TestAPIKeyNotLeakedInErrors(t *testing.T) {
	const key = "sk-oa-SECRET-123"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	url := srv.URL
	srv.Close()
	client := New(key, func(c *Config) { c.BaseURL = url; c.MaxRetries = -1 })
	_, err := model.Collect(context.Background(), client, &model.Request{Model: "gpt-5"})
	if err == nil || strings.Contains(err.Error(), key) {
		t.Fatalf("expected transport error without key, got %v", err)
	}
}
