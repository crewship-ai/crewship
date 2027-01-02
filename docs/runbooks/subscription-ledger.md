# Check historical subscription charges

1. Open a consistent snapshot with `sqlite3 -readonly snapshot.db`. Keep the
   results private. The query reads only billing records.
2. Run the query below. Each row pairs a subscription observation with a
   possible duplicate from the internal cost endpoint. The old endpoint
   tagged both CLI and proxy reports as `sidecar` and omitted the run ID.
   The query uses a 30-second window after the observation and requires
   matching scope, provider, model and token counts.

```sql
SELECT json_extract(s.tags, '$.run_id') AS run_id,
       s.id AS subscription_row, m.id AS possible_duplicate,
       m.ts, m.input_tokens, m.output_tokens, m.cost_usd
FROM cost_ledger AS s
JOIN cost_ledger AS m ON m.workspace_id = s.workspace_id
 AND m.crew_id = s.crew_id AND m.agent_id = s.agent_id
 AND m.ts BETWEEN s.ts AND strftime('%Y-%m-%dT%H:%M:%fZ', s.ts, '+30 seconds')
 AND m.provider = s.provider AND m.model = s.model
 AND m.input_tokens = s.input_tokens AND m.output_tokens = s.output_tokens
WHERE s.billing_mode = 'flat_rate' AND s.credential_id IS NOT NULL
 AND json_extract(s.tags, '$.source') = 'subscription_cli'
 AND m.billing_mode = 'metered' AND m.credential_id IS NULL
 AND json_extract(m.tags, '$.source') = 'sidecar'
 AND (m.input_tokens > 0 OR m.output_tokens > 0)
ORDER BY m.ts, m.id;
```

3. Compare both ledger IDs with the corresponding `llm.call` journal payloads
   and check for a related `cost.incurred`. Zero-dollar duplicates can still
   inflate token totals. Independent calls can match, and delayed settlement
   or different model labels can hide duplicates. A metered row may match
   multiple observations. Do not sum candidates or adjust balances from
   this report alone.
