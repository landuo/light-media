package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"
)

func putSiteMessageSourceFixture(t *testing.T, ctx context.Context, a *App, id, sourceJSON string) {
	t.Helper()
	payload := originalMessageHistoryPayload{
		Notification:  Notification{ID: id, Title: "来源测试", Message: "body"},
		SourceMessage: json.RawMessage(`{"source":` + sourceJSON + `,"title":"来源测试"}`),
	}
	sealed, err := a.Store.Seal(payload)
	if err != nil {
		t.Fatal(err)
	}
	record := notificationRecord{Notification: Notification{ID: id}, ProtectedContent: sealed}
	if err = a.Store.Put(ctx, "notification", id, record); err != nil {
		t.Fatal(err)
	}
}

func TestSiteMessageSourceExistsPreservesSQLValueSemantics(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()
	putSiteMessageSourceFixture(t, ctx, a, "msg_str", `"shared/source:42"`)
	putSiteMessageSourceFixture(t, ctx, a, "msg_num", `42`)
	putSiteMessageSourceFixture(t, ctx, a, "msg_bool", `true`)
	putSiteMessageSourceFixture(t, ctx, a, "msg_float", `1.0`)
	putSiteMessageSourceFixture(t, ctx, a, "msg_null", `null`)
	tx, err := a.Store.reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, tc := range []struct {
		name    string
		source  any
		want    bool
		wantErr bool
	}{
		{"string match", "shared/source:42", true, false},
		{"string miss", "shared/source:43", false, false},
		{"integer match", int64(42), true, false},
		{"json number match", json.Number("42"), true, false},
		{"float does not equal text integer", json.Number("42.0"), false, false},
		// SQLite treats a bound bool as integer 1/0 before CAST AS TEXT.
		{"bool matches integer one", true, true, false},
		{"bool matches text one", "1", true, false},
		{"text true does not match bool", "true", false, false},
		{"integer one matches bool", int64(1), true, false},
		{"null never matches", nil, false, false},
		{"missing", "missing", false, false},
		{"overflow fails before comparing", json.Number("9223372036854775808"), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := a.siteMessageSourceExistsTx(ctx, tx, tc.source)
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("source %#v: got %v, err %v; want %v, err %v", tc.source, got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func BenchmarkSiteMessageSourceExistsManyHistoryRows(b *testing.B) {
	a, err := New(Options{DataDir: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	a.pluginBuiltinDisabled = true
	b.Cleanup(func() { _ = a.Close() })
	ctx := context.Background()
	const rows = 200
	for i := 0; i < rows; i++ {
		id := fmt.Sprintf("msg_bench_%03d", i)
		payload := originalMessageHistoryPayload{
			Notification:  Notification{ID: id, Title: "来源测试", Message: "body"},
			SourceMessage: json.RawMessage(fmt.Sprintf(`{"source":"site/source/%03d"}`, i)),
		}
		sealed, err := a.Store.Seal(payload)
		if err != nil {
			b.Fatal(err)
		}
		if err = a.Store.Put(ctx, "notification", id, notificationRecord{Notification: Notification{ID: id}, ProtectedContent: sealed}); err != nil {
			b.Fatal(err)
		}
	}
	tx, err := a.Store.reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = tx.Rollback() })
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		exists, err := a.siteMessageSourceExistsTx(ctx, tx, "absent/source")
		if err != nil || exists {
			b.Fatalf("exists=%v err=%v", exists, err)
		}
	}
}
