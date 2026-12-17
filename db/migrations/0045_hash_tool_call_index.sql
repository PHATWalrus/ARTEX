-- Replace raw tool_use_id btree indexes with IMMUTABLE / FIPS-safe
-- hashtextextended(tool_use_id, 0) so long model tool-call IDs (e.g. Gemini
-- thought signatures > 2704 bytes, #1660) do not overflow Postgres btree index
-- tuples.
DROP INDEX IF EXISTS idx_act_tool_call;
CREATE INDEX IF NOT EXISTS idx_act_tool_call ON activity(exploration_id, hashtextextended(tool_use_id, 0), id)
    WHERE kind IN ('tool_use', 'tool_result');

DROP INDEX IF EXISTS idx_conv_act_tool_call;
CREATE INDEX IF NOT EXISTS idx_conv_act_tool_call ON conversation_activities(conversation_id, hashtextextended(tool_use_id, 0), id)
    WHERE kind IN ('tool_use', 'tool_result');
