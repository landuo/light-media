package brushflowlanduo

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func largeRecordPayload(n int) json.RawMessage {
	rows := make([]string, 0, n)
	for i := 0; i < n; i++ {
		rows = append(rows, `"`+strings.Repeat("h", 39)+string(rune('0'+i%10))+`":{"title":"owned record","size":10737418240,"downloaded":1073741824,"uploaded":0,"progress":0.1,"deleted":false}`)
	}
	return json.RawMessage("{" + strings.Join(rows, ",") + "}")
}

type rawGetHost struct {
	payload json.RawMessage
	calls   int
}

func (h *rawGetHost) caller(_ context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
	h.calls++
	return h.payload, nil
}

// Raw object validation moved from standardHost.Get into record decoding, so
// malformed or trailing data must still fail before any record is used.
func TestMalformedHostRecordsStillFail(t *testing.T) {
	cases := map[string]string{
		"truncated": `{"broken":`,
		"trailing":  `{"a":{"title":"x"}} trailing`,
		"two":       `{"a":{}} {"b":{}}`,
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			host := &rawGetHost{payload: json.RawMessage(payload)}
			ctx := withBrushHost(context.Background(), host.caller)
			core := newCore(&standardHost{}, Config{})
			if _, err := core.records(ctx, "task", "torrents"); err == nil {
				t.Fatal("malformed records were accepted")
			}
		})
	}
	good := `{"a":{"title":"x"}}` + "\n\t "
	host := &rawGetHost{payload: json.RawMessage(good)}
	ctx := withBrushHost(context.Background(), host.caller)
	core := newCore(&standardHost{}, Config{})
	records, err := core.records(ctx, "task", "torrents")
	if err != nil || len(records.Order) != 1 || records.Values["a"]["title"] != "x" {
		t.Fatalf("valid records = %v, %v", records, err)
	}
}

func BenchmarkStandardHostGetRecordObject(b *testing.B) {
	payload := largeRecordPayload(400)
	host := &rawGetHost{payload: payload}
	ctx := withBrushHost(context.Background(), host.caller)
	s := &standardHost{}
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	for b.Loop() {
		value, err := s.Get(ctx, "task.owned.torrents")
		if err != nil {
			b.Fatal(err)
		}
		if _, ok := value.(json.RawMessage); !ok {
			b.Fatalf("value type %T", value)
		}
	}
}
