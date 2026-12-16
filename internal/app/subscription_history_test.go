package app

import (
	"context"
	"encoding/json"
	"testing"
)

func TestSubscriptionHistoryListFilterAndDelete(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	for id, row := range map[string]string{
		"h_tv": `{"id":"h_tv","name":"示例剧","type":"电视剧","season":1,"date":"2026-12-16 10:00:00"}`,
		"h_mv": `{"id":"h_mv","name":"示例电影","type":"电影","date":"2026-12-15 10:00:00"}`,
	} {
		sealed, err := a.pluginStore.seal("subscription_history", "system", id, json.RawMessage(row))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.Store.DB.ExecContext(ctx, `INSERT INTO plugin_record(kind,id,payload,updated_at) VALUES('subscription_history',?,?,?)`, id, sealed, now()); err != nil {
			t.Fatal(err)
		}
	}
	list, err := a.subscriptionHistory(ctx, "电视剧", 1, 30)
	if err != nil || len(list) != 1 || string(list[0]) != `{"id":"h_tv","name":"示例剧","type":"电视剧","season":1,"date":"2026-12-16 10:00:00"}` {
		t.Fatalf("filtered history = %s (%v)", list, err)
	}
	all, err := a.subscriptionHistory(ctx, "", 1, 30)
	if err != nil || len(all) != 2 {
		t.Fatalf("all history = %d (%v)", len(all), err)
	}
	if _, err := a.deleteSubscriptionHistory(ctx, "h_mv"); err != nil {
		t.Fatal(err)
	}
	all, err = a.subscriptionHistory(ctx, "", 1, 30)
	if err != nil || len(all) != 1 || string(all[0]) != `{"id":"h_tv","name":"示例剧","type":"电视剧","season":1,"date":"2026-12-16 10:00:00"}` {
		t.Fatalf("history after delete = %s (%v)", all, err)
	}
}
