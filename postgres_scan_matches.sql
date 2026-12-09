INSERT INTO key_candidates (digest, wrapped, key_id)
SELECT DISTINCT digest, wrapped, key_id FROM pg_temp.scan_candidates
ON CONFLICT DO NOTHING;

-- Match new keys to coins that were already present when the batch began.
INSERT INTO key_aliases (script, key_id, address, height)
SELECT c.script, c.key_id, c.address, c.height
FROM pg_temp.scan_candidates c
WHERE EXISTS (
    SELECT 1 FROM coins o
    LEFT JOIN pg_temp.scan_spent s USING (txid, vout)
    WHERE o.script = c.script AND (s.sequence IS NULL OR s.sequence > c.sequence)
)
ON CONFLICT DO NOTHING;

-- Include outputs created in this batch if their key was known before they were spent.
WITH new_keys AS (
    SELECT p.id, n.height, n.sequence FROM pg_temp.scan_new_keys n JOIN public_keys p USING (key_x)
)
INSERT INTO key_aliases (script, key_id, address, height)
SELECT f.script, k.key_id, f.address, MIN(GREATEST(f.height, n.height))
FROM pg_temp.scan_funding f
JOIN key_candidates k USING (digest, wrapped)
LEFT JOIN new_keys n ON n.id = k.key_id
WHERE f.spent_after > COALESCE(n.sequence, 0)
GROUP BY f.script, k.key_id, f.address
ON CONFLICT DO NOTHING;

WITH first AS (
    SELECT DISTINCT ON (script, key_bytes, kind) *
    FROM pg_temp.scan_evidence
    ORDER BY script, key_bytes, kind, sequence
)
INSERT INTO key_observations (script, key_bytes, kind, key_id, address, height, txid, position)
SELECT f.script, f.key_bytes, f.kind, k.id, f.address, f.height, f.txid, f.position
FROM first f JOIN public_keys k USING (key_x)
WHERE NOT EXISTS (
    SELECT 1 FROM key_observations o
    WHERE o.key_id = k.id AND o.script = f.script AND o.key_bytes = f.key_bytes AND o.kind = f.kind
);
