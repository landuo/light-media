package app

import (
	"strings"
	"testing"
	"time"
)

func TestQueueLaneQueriesUsePartialIndexes(t *testing.T) {
	a := newTestApp(t)
	now := time.Now().Unix()
	base := func(hint string) string {
		return `SELECT id FROM jobs ` + hint + ` WHERE state='queued'
			AND (kind!='download' OR COALESCE(json_extract(payload,'$._ordinary_search_attempt'),'')='')
			AND run_at<=? AND (kind='asset_check' OR ?)`
	}
	cases := []struct {
		name, query, index string
		args               []any
	}{
		{"local", base("INDEXED BY jobs_local_queued") + ` AND kind NOT IN ` + localQueueKindsSQL + ` ORDER BY run_at,created_at LIMIT 1`, "jobs_local_queued", []any{now, 1}},
		{"subscription", base("INDEXED BY jobs_subscription_queued") + ` AND kind='subscription' ORDER BY run_at,created_at LIMIT 1`, "jobs_subscription_queued", []any{now, 1}},
		{"external", base("INDEXED BY jobs_external_queued") + ` AND kind IN ` + externalJobKindsSQL + ` ORDER BY run_at,created_at LIMIT 1`, "jobs_external_queued", []any{now, 1}},
		{"import-claim", `SELECT id FROM jobs INDEXED BY jobs_import_queued WHERE kind='import' AND state='queued' AND (created_at>? OR (created_at=? AND id>?)) ORDER BY created_at,id LIMIT ?`, "jobs_import_queued", []any{"", "", "", 64}},
		{"import-delay", `SELECT MIN(run_at) FROM jobs INDEXED BY jobs_import_queued_due WHERE state='queued' AND kind='import'`, "jobs_import_queued_due", nil},
	}
	for _, tc := range cases {
		plan := displayQueryPlan(t, a, tc.query, tc.args...)
		if !strings.Contains(plan, tc.index) {
			t.Fatalf("%s query did not use %s: %s", tc.name, tc.index, plan)
		}
	}
}
