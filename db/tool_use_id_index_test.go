package db

import (
	_ "embed"
	"os"
	"strings"
	"testing"
)

// TestLongToolUseIDIndexedWithoutBtreeOverflow verifies issue #1660: long
// Gemini thought-signature tool_use_id values (>2704 bytes) insert and query
// cleanly in both activity and conversation_activities without overflowing
// Postgres btree index tuples.
func TestLongToolUseIDIndexedWithoutBtreeOverflow(t *testing.T) {
	// Static invariant check runs even without PG: both indexes use hashed tool_use_id.
	schema, err := os.ReadFile("schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{
		"CREATE INDEX IF NOT EXISTS idx_act_tool_call ON activity(exploration_id, sha256(convert_to(tool_use_id, 'UTF8')), id)",
		"CREATE INDEX IF NOT EXISTS idx_conv_act_tool_call ON conversation_activities(conversation_id, sha256(convert_to(tool_use_id, 'UTF8')), id)",
	} {
		if !strings.Contains(string(schema), needle) {
			t.Fatalf("schema.sql missing hashed index %q", needle)
		}
	}

	d, err := Open(testDSN(t))
	if err != nil {
		SkipPGUnavailable(t, err)
	}
	t.Cleanup(func() { _ = d.Close() })
	expID, err := d.CreateExploration("long tool_use_id index test", "goal")
	if err != nil {
		t.Fatal(err)
	}
	longID := "call_1__thought__" + strings.Repeat("A", 6500)
	if _, err := d.Exploration(expID).AppendActivity(Activity{
		Worker:    "work#1",
		Kind:      "tool_use",
		Tool:      "Bash",
		ToolUseID: longID,
		Summary:   "test long id",
	}); err != nil {
		t.Fatalf("AppendActivity with long tool_use_id failed: %v", err)
	}
	var gotID string
	if err := d.QueryRow(
		`SELECT tool_use_id FROM activity WHERE exploration_id=$1 AND sha256(convert_to(tool_use_id, 'UTF8')) = sha256(convert_to($2, 'UTF8')) AND tool_use_id=$2 AND kind='tool_use'`,
		expID, longID,
	).Scan(&gotID); err != nil || gotID != longID {
		t.Fatalf("query activity by long tool_use_id: got=%q err=%v", gotID, err)
	}

	conv, err := d.CreateConversation("chat", "long tool id", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.AppendConvActivity(conv.ID, Activity{
		Worker:    "chat",
		Kind:      "tool_use",
		Tool:      "WebFetch",
		ToolUseID: longID,
		Summary:   "test long conv id",
	}); err != nil {
		t.Fatalf("AppendConvActivity with long tool_use_id failed: %v", err)
	}
	gotID = ""
	if err := d.QueryRow(
		`SELECT tool_use_id FROM conversation_activities WHERE conversation_id=$1 AND sha256(convert_to(tool_use_id, 'UTF8')) = sha256(convert_to($2, 'UTF8')) AND tool_use_id=$2 AND kind='tool_use'`,
		conv.ID, longID,
	).Scan(&gotID); err != nil || gotID != longID {
		t.Fatalf("query conversation_activities by long tool_use_id: got=%q err=%v", gotID, err)
	}
}
