package app

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// The NAS HDD scans below used to dominate first paint: import/plans and the
// asset list read the whole payload table, /api/message/web sorted every row.
// These covering indexes must stay in the query plans.
func TestRecordListIndexesCoverSlowPageQueries(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	for i := 0; i < 200; i++ {
		if _, err := a.Store.DB.ExecContext(ctx,
			`INSERT INTO import_plan(id,payload,updated_at,record_kind) VALUES(?,?,?,?)`,
			fmt.Sprintf("plan_%d", i), `{"id":"x"}`, "2026-12-04T00:00:00Z", "import_plan"); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Store.DB.ExecContext(ctx,
			`INSERT INTO library_asset(id,payload,updated_at,record_kind) VALUES(?,?,?,?)`,
			fmt.Sprintf("asset_%d", i), `{"id":"x"}`, "2026-12-04T00:00:00Z", "asset"); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Store.DB.ExecContext(ctx,
			`INSERT INTO message(uid,payload,updated_at,record_kind,read) VALUES(?,?,?,?,0)`,
			fmt.Sprintf("message_%d", i), `{"created_at":"2026-12-04T00:00:00Z"}`, "2026-12-04T00:00:00Z", "notification"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.Store.DB.ExecContext(ctx, `ANALYZE`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, query, index string
	}{
		{
			"import plan list",
			`SELECT payload FROM import_plan WHERE record_kind='import_plan' ORDER BY updated_at DESC,id LIMIT 100`,
			"import_plan_list",
		},
		{
			"library asset list",
			`SELECT payload FROM library_asset WHERE record_kind='asset' ORDER BY updated_at DESC,id LIMIT 500`,
			"library_asset_list",
		},
		{
			"web message history",
			`SELECT rowid,payload FROM message WHERE record_kind IN ('notification','message') ORDER BY coalesce(json_extract(payload,'$.source_registered_at'),substr(json_extract(payload,'$.created_at'),1,19)) DESC,id DESC LIMIT 20 OFFSET 0`,
			"message_web_order",
		},
	} {
		rows, err := a.Store.reader().QueryContext(ctx, "EXPLAIN QUERY PLAN "+tc.query)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var plan strings.Builder
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err = rows.Scan(&id, &parent, &unused, &detail); err != nil {
				rows.Close()
				t.Fatalf("%s: %v", tc.name, err)
			}
			plan.WriteString(detail)
			plan.WriteString("\n")
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !strings.Contains(plan.String(), tc.index) {
			t.Fatalf("%s plan does not use %s:\n%s", tc.name, tc.index, plan.String())
		}
	}
}
