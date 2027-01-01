-- The saga monitor's expiry mark (history "credit-review-expiry-requested") carries a random ref
-- since PR #1016; POCV no longer matches a ref-less mark by the bare text "review expired". A HELD
-- saga that still carries a ref-less mark (written before refs existed) would never be classified
-- as an expiry and its answer would be taken for an operator's rejection. Drop the ref-less mark
-- and the re-send / stuck entries that belong to it from HELD sagas: the monitor then sees a held
-- saga past its SLA with no mark and queues a fresh expiry command with a ref on its next tick.
-- Data only (no DDL), idempotent (a second run finds no ref-less mark), uses the HELD partial index.
SET LOCAL lock_timeout = '5s';

UPDATE saga_instances s
SET history = COALESCE((
    SELECT jsonb_agg(t.e ORDER BY t.ord)
    FROM jsonb_array_elements(s.history) WITH ORDINALITY AS t(e, ord)
    WHERE t.e->>'event' NOT IN ('credit-review-expiry-requested', 'credit-review-expiry-resent', 'credit-review-expiry-stuck')
), '[]'::jsonb)
WHERE s.status = 'HELD'
  AND CASE WHEN jsonb_typeof(s.history) = 'array' THEN EXISTS (
    SELECT 1 FROM jsonb_array_elements(s.history) AS m(e)
    WHERE m.e->>'event' = 'credit-review-expiry-requested' AND COALESCE(m.e->>'ref', '') = ''
  ) ELSE false END;
