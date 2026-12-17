-- Replace raw tool_use_id btree indexes with FIPS-safe sha256 hashes so long
-- model tool-call IDs (e.g. Gemini thought signatures > 2704 bytes, #1660) do
-- not overflow Postgres btree index tuples.
DROP INDEX IF EXISTS idx_act_tool_call;
CREATE INDEX IF NOT EXISTS idx_act_tool_call ON activity(exploration_id, sha256(convert_to(tool_use_id, 'UTF8')), id)
    WHERE kind IN ('tool_use', 'tool_result');

DROP INDEX IF EXISTS idx_conv_act_tool_call;
CREATE INDEX IF NOT EXISTS idx_conv_act_tool_call ON conversation_activities(conversation_id, sha256(convert_to(tool_use_id, 'UTF8')), id)
    WHERE kind IN ('tool_use', 'tool_result');
