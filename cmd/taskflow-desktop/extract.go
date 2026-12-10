package main

import (
	"fmt"
	"net"
	"net/url"

	"github.com/dedezza1D/taskflow/internal/config"
	"github.com/dedezza1D/taskflow/internal/extract"
	"github.com/dedezza1D/taskflow/internal/llm"
)

// desktopExtractor returns nil when LLM_ENDPOINT is unset. This build promises
// that no document leaves the machine, so the model must be on loopback.
func desktopExtractor(cfg *config.Config) (*extract.Extractor, error) {
	if !cfg.ExtractionEnabled() {
		return nil, nil
	}
	if err := cfg.ValidateExtraction(); err != nil {
		return nil, err
	}
	if err := requireLoopbackURL(cfg.LLMEndpoint); err != nil {
		return nil, err
	}
	return extract.New(llm.New(llm.Config{
		Endpoint:    cfg.LLMEndpoint,
		Model:       cfg.LLMModel,
		Concurrency: cfg.LLMConcurrency,
	}), extract.Options{}), nil
}

// requireLoopbackURL accepts only a loopback IP literal: a name such as
// localhost can be pointed elsewhere.
func requireLoopbackURL(endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("LLM_ENDPOINT is not a URL")
	}
	if ip := net.ParseIP(u.Hostname()); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("LLM_ENDPOINT must be a loopback IP such as 127.0.0.1 in the desktop build")
	}
	return nil
}
