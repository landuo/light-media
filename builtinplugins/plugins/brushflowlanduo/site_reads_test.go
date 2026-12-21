package brushflowlanduo

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// countingSiteHost records host projections fetched during one task check.
type countingSiteHost struct {
	*promotionHost
	siteReads, downloaderReads int
}

func (h *countingSiteHost) Sites(ctx context.Context) ([]Site, error) {
	h.siteReads++
	return h.promotionHost.Sites(ctx)
}

func (h *countingSiteHost) Downloader(ctx context.Context, name string) (*Downloader, error) {
	h.downloaderReads++
	return h.promotionHost.Downloader(ctx, name)
}

// One check must resolve the site projection and downloader service a fixed
// number of times: torrents carrying only the global tag cannot trigger a
// separate full site read per torrent (or twice per newly adopted torrent).
func TestCheckLoadsSitesAndServiceOncePerTask(t *testing.T) {
	now := promotionNow()
	task := promotionTask()
	delete(task.Row, "del_no_free")
	host := &countingSiteHost{promotionHost: &promotionHost{now: now, data: map[string]json.RawMessage{}}}
	torrents := make([]DownloadState, 0, 8)
	for i := 0; i < 8; i++ {
		hash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" + string(rune('0'+i))
		torrents = append(torrents, DownloadState{Kind: "qbittorrent", Raw: Row{
			"hash": hash, "name": "title-" + hash[:6], "state": "uploading", "progress": 0.5,
			"total_size": float64(10 << 30), "downloaded": float64(1 << 30), "uploaded": float64(0),
			"ratio": float64(0), "added_on": now.Unix() - 3600, "completion_on": 0,
			"last_activity": now.Unix() - 60, "tags": GlobalTag,
			"tracker": "https://hdhome.org/announce",
		}})
	}
	host.torrents = torrents
	core := newCore(host, Config{Settings: Row{"enabled": true}, Tasks: []Task{task}})
	if err := core.runCheck(context.Background(), task, Row{}); err != nil {
		t.Fatal(err)
	}
	// One site projection for reference validation; the same list resolves
	// every global-tag torrent's site and builds its adopted record.
	if host.siteReads != 1 {
		t.Fatalf("site projections = %d, want 1 for 8 global-tag torrents", host.siteReads)
	}
	// One selected downloader service in runCheck and one in CleanupTaskTag.
	if host.downloaderReads != 2 {
		t.Fatalf("downloader service reads = %d, want 2", host.downloaderReads)
	}
}

// countingPutHost counts full record-set saves by task data name.
type countingPutHost struct {
	*promotionHost
	puts map[string]int
}

func (h *countingPutHost) Put(ctx context.Context, key string, value any) error {
	if parts := strings.Split(key, "."); len(parts) == 3 && parts[0] == "task" {
		h.puts[parts[2]]++
	}
	return h.promotionHost.Put(ctx, key, value)
}

// A steady check with no tag membership changes and nothing old enough to
// archive must not rewrite the large record sets unchanged. Progress and
// final totals are still persisted before the check returns.
func TestCheckSkipsUnchangedRecordSetWrites(t *testing.T) {
	now := promotionNow()
	task := promotionTask()
	task.Row["auto_archive_days"] = 1
	hash := "1212121212121212121212121212121212121212"
	record := promotionRecord(task, hash, now, 1)
	torrent := promotionTorrent(task, hash, now, 1)
	host := &countingPutHost{promotionHost: &promotionHost{now: now, data: map[string]json.RawMessage{}, torrents: []DownloadState{torrent}}, puts: map[string]int{}}
	raw, err := json.Marshal(Rows{hash: record})
	if err != nil {
		t.Fatal(err)
	}
	host.data[taskKey(task.ID(), "torrents")] = raw
	core := newCore(host, Config{Settings: Row{"enabled": true}, Tasks: []Task{task}})
	if err := core.runCheck(context.Background(), task, Row{}); err != nil {
		t.Fatal(err)
	}
	if host.puts["unmanaged"] != 0 || host.puts["archived"] != 0 {
		t.Fatalf("unchanged record sets were rewritten: %v", host.puts)
	}
	if host.puts["torrents"] != 2 || host.puts["statistic"] != 1 {
		t.Fatalf("remaining writes = %v, want progress+final torrents and statistic", host.puts)
	}
}
