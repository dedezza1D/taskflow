package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func serve(t *testing.T, status int, body string, seen *chatRequest) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/chat" {
			t.Errorf("path = %s, want /api/chat", r.URL.Path)
		}
		if seen != nil {
			if err := json.NewDecoder(r.Body).Decode(seen); err != nil {
				t.Errorf("request is not JSON: %v", err)
			}
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return New(Config{Endpoint: srv.URL + "/", Model: "m:7b"})
}

func TestChatSendsSchemaAndReadsUsage(t *testing.T) {
	var seen chatRequest
	c := serve(t, http.StatusOK,
		`{"model":"m:7b","message":{"role":"assistant","content":"{\"ok\":true}"},"done":true,"done_reason":"stop","prompt_eval_count":120,"eval_count":7}`,
		&seen)

	resp, err := c.Chat(context.Background(), Request{System: "s", User: "u", Schema: json.RawMessage(`{"type":"object"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if string(resp.Content) != `{"ok":true}` || resp.Model != "m:7b" || resp.InputTokens != 120 || resp.OutputTokens != 7 || resp.Truncated {
		t.Fatalf("response = %+v", resp)
	}
	if seen.Stream || string(seen.Format) != `{"type":"object"}` {
		t.Fatalf("request must be non-streaming and carry the schema: %+v", seen)
	}
	if seen.Options["temperature"] != float64(0) || seen.Options["seed"] != float64(seed) {
		t.Fatalf("request must be deterministic: %v", seen.Options)
	}
	if len(seen.Messages) != 2 || seen.Messages[0].Role != "system" || seen.Messages[1].Content != "u" {
		t.Fatalf("messages = %+v", seen.Messages)
	}
}

func TestChatFlagsAnAnswerCutAtTheTokenLimit(t *testing.T) {
	c := serve(t, http.StatusOK,
		`{"model":"m:7b","message":{"role":"assistant","content":"{\"findings\":["},"done":true,"done_reason":"length"}`, nil)
	resp, err := c.Chat(context.Background(), Request{})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Truncated {
		t.Fatal("done_reason length must mark the answer truncated")
	}
}

// Error bodies can echo the prompt, and errors end up in the execution ledger
// and in spans.
func TestErrorStatusIsTypedAndCarriesNoBody(t *testing.T) {
	const echoed = "Maria da Silva"
	_, err := serve(t, http.StatusServiceUnavailable, `{"error":"cannot process `+echoed+`"}`, nil).
		Chat(context.Background(), Request{})
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusServiceUnavailable {
		t.Fatalf("err = %v, want StatusError 503", err)
	}
	if strings.Contains(err.Error(), echoed) {
		t.Fatalf("error leaks the response body: %v", err)
	}
}

func TestWaitingForASlotCountsAgainstTheContext(t *testing.T) {
	c := New(Config{Endpoint: "http://127.0.0.1:1", Model: "m", Concurrency: 1})
	c.sem <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := c.Chat(ctx, Request{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
}
