package pipeline

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/dedezza1D/taskflow/internal/extract"
	"github.com/dedezza1D/taskflow/internal/observability"
	"github.com/dedezza1D/taskflow/internal/pii"
	"github.com/dedezza1D/taskflow/internal/store"
)

const (
	ExtractOK       = "ok"
	ExtractPartial  = "partial"
	ExtractDisabled = "disabled"
)

// ExtractionArtifact is the extract stage's checkpoint. Like FindingsArtifact it
// holds positions, never text: the model's quotes are dropped once located.
type ExtractionArtifact struct {
	DocumentID       string              `json:"document_id"`
	ExtractorVersion string              `json:"extractor_version"`
	Status           string              `json:"status"`
	Model            string              `json:"model,omitempty"`
	Windows          int                 `json:"windows"`
	Skipped          int                 `json:"skipped"`
	Unparsed         int                 `json:"unparsed"`
	Counts           map[string]int      `json:"counts"`
	Findings         []pii.Finding       `json:"findings"`
	Attributes       *extract.Attributes `json:"attributes,omitempty"`
	Discarded        map[string]int      `json:"discarded,omitempty"`
	InputTokens      int                 `json:"input_tokens"`
	OutputTokens     int                 `json:"output_tokens"`
}

// runExtract is checkpoint-first. A model that is down or too slow is a
// retryable error, and the retry resumes here with OCR and PII read from their
// checkpoints. A garbled answer is not an error: the stage completes as
// partial, because the validated findings stand on their own.
func (p *Pipeline) runExtract(ctx context.Context, doc *store.Document, text string, validated []pii.Finding) (*ExtractionArtifact, error) {
	if data, ok, err := p.loadCheckpoint(ctx, doc.ID, StageExtract, KindExtraction); err != nil {
		return nil, err
	} else if ok {
		var ea ExtractionArtifact
		if err := json.Unmarshal(data, &ea); err == nil {
			markCheckpointHit(ctx)
			return &ea, nil
		}
	}

	ea := &ExtractionArtifact{
		DocumentID:       doc.ID.String(),
		ExtractorVersion: extract.Version,
		Status:           ExtractDisabled,
		Counts:           map[string]int{},
	}
	if p.cfg.Extractor != nil {
		res, err := p.extract(ctx, text, validated)
		if err != nil {
			return nil, err
		}
		ea.Status = ExtractOK
		if !res.Complete() {
			ea.Status = ExtractPartial
		}
		ea.Model = res.Model
		ea.Windows, ea.Skipped, ea.Unparsed = res.Windows, res.Skipped, res.Unparsed
		ea.Findings = res.Findings
		ea.Counts = pii.Counts(res.Findings)
		ea.Attributes = &res.Attributes
		ea.Discarded = res.Discarded
		ea.InputTokens, ea.OutputTokens = res.InputTokens, res.OutputTokens
	}

	data, err := json.MarshalIndent(ea, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal extraction: %w", err)
	}
	if err := p.saveCheckpoint(ctx, doc.ID, StageExtract, KindExtraction, objectKey(doc.ID, "extraction.json"), data); err != nil {
		return nil, err
	}

	observability.ExtractStatusTotal.WithLabelValues(ea.Status).Inc()
	for reason, n := range ea.Discarded {
		observability.ExtractDiscardedTotal.WithLabelValues(reason).Add(float64(n))
	}
	return ea, nil
}

func (p *Pipeline) extract(ctx context.Context, text string, validated []pii.Finding) (*extract.Result, error) {
	ectx := ctx
	if p.cfg.ExtractTimeout > 0 {
		var cancel context.CancelFunc
		ectx, cancel = context.WithTimeout(ctx, p.cfg.ExtractTimeout)
		defer cancel()
	}
	res, err := p.cfg.Extractor.Extract(ectx, text, validated)
	switch {
	case err == nil:
		return res, nil
	case ctx.Err() != nil:
		return nil, fmt.Errorf("semantic extraction cancelled: %w", ctx.Err())
	case ectx.Err() != nil:
		return nil, fmt.Errorf("semantic extraction timed out: %w", ectx.Err())
	default:
		return nil, fmt.Errorf("semantic model unavailable: %w", err)
	}
}
