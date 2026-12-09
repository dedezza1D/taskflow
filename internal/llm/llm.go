// Package llm is a minimal client for a local Ollama server. Prompts and
// answers never leave it in an error, log line or span: only token counts and
// durations do.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/dedezza1D/taskflow/internal/observability"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

// seed is fixed so that, at temperature 0, rerunning a document on the same
// model gives the same answer.
const seed = 42

const maxResponseBytes = 4 << 20

type Config struct {
	Endpoint    string
	Model       string
	Concurrency int
	MaxTokens   int
}

type Request struct {
	System string
	User   string
	// Schema constrains the answer to this JSON Schema.
	Schema json.RawMessage
}

type Response struct {
	Content      []byte
	Model        string
	InputTokens  int
	OutputTokens int
	// Truncated means generation hit the token limit, so Content is likely cut.
	Truncated bool
}

// StatusError is a non-2xx answer. The body is not kept: it can echo the prompt.
type StatusError struct{ Code int }

func (e *StatusError) Error() string { return fmt.Sprintf("model server answered %d", e.Code) }

type Client struct {
	cfg  Config
	http *http.Client
	sem  chan struct{}
}

func New(cfg Config) *Client {
	if cfg.Concurrency < 1 {
		cfg.Concurrency = 1
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = 2048
	}
	cfg.Endpoint = strings.TrimRight(cfg.Endpoint, "/")
	return &Client{cfg: cfg, http: &http.Client{}, sem: make(chan struct{}, cfg.Concurrency)}
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model    string          `json:"model"`
	Messages []message       `json:"messages"`
	Stream   bool            `json:"stream"`
	Format   json.RawMessage `json:"format,omitempty"`
	Options  map[string]any  `json:"options"`
}

type chatResponse struct {
	Model           string  `json:"model"`
	Message         message `json:"message"`
	DoneReason      string  `json:"done_reason"`
	PromptEvalCount int     `json:"prompt_eval_count"`
	EvalCount       int     `json:"eval_count"`
}

// Chat sends one request. Calls beyond Concurrency wait for a free slot, and
// the wait counts against ctx.
func (c *Client) Chat(ctx context.Context, req Request) (*Response, error) {
	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	ctx, span := otel.Tracer("taskflow/llm").Start(ctx, "chat "+c.cfg.Model)
	defer span.End()
	span.SetAttributes(
		attribute.String("gen_ai.operation.name", "chat"),
		attribute.String("gen_ai.system", "ollama"),
		attribute.String("gen_ai.request.model", c.cfg.Model),
		attribute.Float64("gen_ai.request.temperature", 0),
		attribute.Int("gen_ai.request.seed", seed),
		attribute.Int("gen_ai.request.max_tokens", c.cfg.MaxTokens),
	)

	start := time.Now()
	resp, err := c.chat(ctx, req)
	if err != nil {
		observability.LLMRequestDuration.WithLabelValues(c.cfg.Model, "error").Observe(time.Since(start).Seconds())
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	observability.LLMRequestDuration.WithLabelValues(c.cfg.Model, "ok").Observe(time.Since(start).Seconds())
	observability.LLMTokensTotal.WithLabelValues(c.cfg.Model, "input").Add(float64(resp.InputTokens))
	observability.LLMTokensTotal.WithLabelValues(c.cfg.Model, "output").Add(float64(resp.OutputTokens))

	finish := "stop"
	if resp.Truncated {
		finish = "length"
	}
	span.SetAttributes(
		attribute.String("gen_ai.response.model", resp.Model),
		attribute.Int("gen_ai.usage.input_tokens", resp.InputTokens),
		attribute.Int("gen_ai.usage.output_tokens", resp.OutputTokens),
		attribute.StringSlice("gen_ai.response.finish_reasons", []string{finish}),
	)
	return resp, nil
}

func (c *Client) chat(ctx context.Context, req Request) (*Response, error) {
	body, err := json.Marshal(chatRequest{
		Model: c.cfg.Model,
		Messages: []message{
			{Role: "system", Content: req.System},
			{Role: "user", Content: req.User},
		},
		Format:  req.Schema,
		Options: map[string]any{"temperature": 0, "seed": seed, "num_predict": c.cfg.MaxTokens},
	})
	if err != nil {
		return nil, fmt.Errorf("encode chat request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.Endpoint+"/api/chat", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build chat request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	res, err := c.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("model server unreachable: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, &StatusError{Code: res.StatusCode}
	}

	var out chatResponse
	if err := json.NewDecoder(io.LimitReader(res.Body, maxResponseBytes)).Decode(&out); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("model server sent an unreadable response")
	}
	return &Response{
		Content:      []byte(out.Message.Content),
		Model:        out.Model,
		InputTokens:  out.PromptEvalCount,
		OutputTokens: out.EvalCount,
		Truncated:    out.DoneReason == "length",
	}, nil
}
