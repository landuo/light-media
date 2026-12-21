package mergemessagenotify

import (
	"context"
	"testing"
)

// Dispatch routes one event across registered channels; it must not deep-copy
// every channel's form schema just to find a display name.
func BenchmarkDispatchEventRegisteredChannels(b *testing.B) {
	defs, _ := definitions()
	key := defs[0].Key
	p := New(Host{Log: func(context.Context, string, string) {}})
	p.config = map[string]any{"enable": true, "enable_channels": []any{key}, "channel_strategy": "ALL_SELECTED"}
	p.registered = defs
	event := map[string]any{"title": "标题", "text": "内容"}
	send := func(context.Context, string, Message) (any, error) { return true, nil }
	b.ReportAllocs()
	for b.Loop() {
		if report := p.dispatch(context.Background(), event, send); report.Success != 1 {
			b.Fatalf("dispatch report = %+v", report)
		}
	}
}
