-- Every pending memory governance decision must have a typed user-facing
-- proposal. The proposal stores only an aggregate reference; candidate and
-- relation content remains in the canonical World tables.
UPDATE memory_candidates
SET expires_at = datetime(created_at, '+30 days')
WHERE decision_state = 'pending' AND expires_at IS NULL;

INSERT INTO proposals
    (id, title, body, action_plan, urgency, source_commitment, state,
     created_at, expires_at, decided_at, action_kind, action_ref,
     scope, user_id, session_id, sensitivity, source_kind, source_ref, revision)
SELECT
    'proposal_' || id,
    'Review proposed memory',
    'Inspect it with /memory candidates. Accept stores the candidate; dismiss rejects it.',
    '', 1, '', 'pending',
    CAST(strftime('%s', created_at) AS INTEGER),
    CAST(strftime('%s', expires_at) AS INTEGER), 0,
    'memory_candidate', id,
    scope, user_id, session_id, sensitivity,
    'memory_candidate', id, 1
FROM memory_candidates
WHERE decision_state = 'pending'
  AND NOT EXISTS (
      SELECT 1 FROM proposals
      WHERE source_kind = 'memory_candidate'
        AND source_ref = memory_candidates.id
  );

UPDATE proposals
SET action_kind = 'memory_candidate', action_ref = source_ref
WHERE source_kind = 'memory_candidate' AND source_ref != '' AND state = 'pending';

UPDATE proposals
SET action_kind = 'memory_relation', action_ref = source_ref
WHERE source_kind = 'memory_relation' AND source_ref != '' AND state = 'pending';

CREATE UNIQUE INDEX IF NOT EXISTS idx_proposals_memory_review_source
    ON proposals(source_kind, source_ref)
    WHERE source_kind IN ('memory_candidate', 'memory_relation') AND source_ref != '';

CREATE INDEX IF NOT EXISTS idx_memory_candidates_pending_expiry
    ON memory_candidates(expires_at, id)
    WHERE decision_state = 'pending' AND expires_at IS NOT NULL;
