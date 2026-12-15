package app

import (
	"strings"
	"testing"
)

// matchingSubscriptions must carry record_kind so SQLite can use the partial
// subscription_media_key_status index; without it, every call scans all rows.
func TestMatchingSubscriptionsUsesMediaKeyIndex(t *testing.T) {
	a := newTestApp(t)
	plan := displayQueryPlan(t, a, `SELECT uid,COALESCE(json_extract(payload,'$.season'),0),json_extract(payload,'$.state')
		FROM subscribe WHERE record_kind='subscription' AND (json_extract(payload,'$.media.media_type')||':'||json_extract(payload,'$.media.id'))=?
		AND json_extract(payload,'$.state') NOT IN ('cancelled','canceled') ORDER BY updated_at DESC,uid`, "movie:1")
	if !strings.Contains(plan, "subscription_media_key") || !strings.Contains(plan, "<expr>=?") || strings.Contains(plan, "SCAN subscribe") {
		t.Fatalf("subscription media lookup is not an indexed seek: %s", plan)
	}
}
