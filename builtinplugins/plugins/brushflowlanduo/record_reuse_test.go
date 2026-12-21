package brushflowlanduo

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

type countingGetHost struct {
	*promotionHost
	gets map[string]int
}

func (h *countingGetHost) Get(ctx context.Context, key string) (any, error) {
	if parts := strings.Split(key, "."); len(parts) == 3 && parts[0] == "task" {
		h.gets[parts[2]]++
	}
	return h.promotionHost.Get(ctx, key)
}

// A check that archives a due deleted record already holds both record sets;
// the final totals must not reload and decode them from the host again.
func TestCheckRecalculateReusesLoadedRecordSets(t *testing.T) {
	now := promotionNow()
	task := promotionTask()
	task.Row["auto_archive_days"] = 1
	hash := "3434343434343434343434343434343434343434"
	record := promotionRecord(task, hash, now, .5)
	record["deleted"] = true
	record["deleted_time"] = float64(now.Unix() - 2*86400)
	host := &countingGetHost{promotionHost: &promotionHost{now: now, data: map[string]json.RawMessage{}, torrents: []DownloadState{}}, gets: map[string]int{}}
	raw, err := json.Marshal(Rows{hash: record})
	if err != nil {
		t.Fatal(err)
	}
	host.data[taskKey(task.ID(), "torrents")] = raw
	core := newCore(host, Config{Settings: Row{"enabled": true}, Tasks: []Task{task}})
	if err := core.runCheck(context.Background(), task, Row{}); err != nil {
		t.Fatal(err)
	}
	if host.gets["torrents"] != 1 || host.gets["archived"] != 1 {
		t.Fatalf("record set reads = %v, want one torrents and one archived load", host.gets)
	}
	stat, err := core.statistic(context.Background(), task.ID())
	if err != nil || number(stat["count"]) != 1 || number(stat["deleted"]) != 1 || number(stat["unarchived"]) != 0 {
		t.Fatalf("statistic after archive = %v, %v", stat, err)
	}
}
