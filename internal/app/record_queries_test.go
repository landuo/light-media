package app

import (
	"context"
	"encoding/json"
	"testing"
)

func TestDomainListQueriesKeepTheirOwnKindOrderAndBounds(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := a.Store.DB.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO import_plan(id,payload,updated_at,record_kind) VALUES('plan_a','{"id":"a"}','2026-12-04T00:00:02Z','import_plan')`)
	exec(`INSERT INTO import_plan(id,payload,updated_at,record_kind) VALUES('plan_b','{"id":"b"}','2026-12-04T00:00:01Z','import_plan')`)
	exec(`INSERT INTO import_plan(id,payload,updated_at,record_kind) VALUES('plan_x','{"id":"x"}','2026-12-04T00:00:03Z','other')`)
	exec(`INSERT INTO library_asset(id,payload,updated_at,record_kind) VALUES('asset_a','{"id":"a"}','2026-12-04T00:00:01Z','asset')`)
	exec(`INSERT INTO library_asset(id,payload,updated_at,record_kind) VALUES('asset_x','{"id":"x"}','2026-12-04T00:00:02Z','candidate')`)
	exec(`INSERT INTO downloadhistory(uid,payload,updated_at,record_kind) VALUES('intent_a','{"id":"a"}','2026-12-04T00:00:01Z','intent')`)
	exec(`INSERT INTO downloadhistory(uid,payload,updated_at,record_kind) VALUES('native_a','{"id":"n"}','2026-12-04T00:00:02Z','native_download')`)
	exec(`INSERT INTO message(uid,payload,updated_at,record_kind,read) VALUES('notice_a','{"id":"a"}','2026-12-04T00:00:01Z','notification',0)`)
	exec(`INSERT INTO message(uid,payload,updated_at,record_kind,read) VALUES('web_a','{"id":"w"}','2026-12-04T00:00:02Z','message',0)`)
	exec(`INSERT INTO plugin_record(kind,id,payload,updated_at) VALUES('audit','audit_a','{"id":"a"}','2026-12-04T00:00:01Z')`)
	exec(`INSERT INTO plugin_record(kind,id,payload,updated_at) VALUES('app_state','state_a','{"id":"s"}','2026-12-04T00:00:02Z')`)
	exec(`INSERT INTO subscribe(uid,payload,updated_at,record_kind,state) VALUES('sub_active','{"id":"active","state":"active"}','2026-12-04T00:00:01Z','subscription','active')`)
	exec(`INSERT INTO subscribe(uid,payload,updated_at,record_kind,state) VALUES('sub_done','{"id":"done","state":"completed"}','2026-12-04T00:00:02Z','subscription','completed')`)

	ids := func(rows []json.RawMessage) []string {
		out := make([]string, 0, len(rows))
		for _, row := range rows {
			var value struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(row, &value); err != nil {
				t.Fatal(err)
			}
			out = append(out, value.ID)
		}
		return out
	}
	equal := func(name string, got []json.RawMessage, want ...string) {
		t.Helper()
		values := ids(got)
		if len(values) != len(want) {
			t.Fatalf("%s returned %v, want %v", name, values, want)
		}
		for i := range want {
			if values[i] != want[i] {
				t.Fatalf("%s returned %v, want %v", name, values, want)
			}
		}
	}

	plans, err := a.importPlanRecords(ctx, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	equal("import plans", plans, "a", "b")
	paged, err := a.importPlanRecords(ctx, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	equal("import plans page", paged, "b")

	assets, err := a.libraryAssetRecords(ctx, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	equal("library assets", assets, "a")

	intents, err := a.downloadIntentRecords(ctx, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	equal("download intents", intents, "a")
	native, err := a.nativeDownloadRecords(ctx, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	equal("native downloads", native, "n")

	notices, err := a.notificationRecords(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	equal("notifications", notices, "a")

	audits, err := a.auditRecords(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	equal("audit", audits, "a")

	active, err := a.activeSubscriptionRecords(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	equal("active subscriptions", active, "active")
}
