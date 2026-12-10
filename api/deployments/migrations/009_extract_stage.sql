-- The semantic extraction stage checkpoints like the others, so the stage
-- column has to admit it. Dropped and re-added, so safe to re-run.
ALTER TABLE document_artifacts DROP CONSTRAINT IF EXISTS document_artifacts_stage_check;
ALTER TABLE document_artifacts ADD CONSTRAINT document_artifacts_stage_check
  CHECK (stage IN ('ocr','pii','extract','report'));
