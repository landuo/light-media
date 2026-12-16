package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"light-media/internal/catalog"
)

type historyParityPageResult struct {
	Items    []transferHistoryItem `json:"items"`
	Total    int                   `json:"total"`
	Page     int                   `json:"page"`
	PageSize int                   `json:"page_size"`
}

type historyParityQueueFile struct {
	ID        string `json:"id"`
	Source    string `json:"source"`
	Target    string `json:"target"`
	Status    string `json:"status"`
	Error     string `json:"error"`
	JobID     string `json:"job_id"`
	JobState  string `json:"job_state"`
	Size      int64  `json:"size"`
	CanCancel bool   `json:"can_cancel"`
}

type historyParityQueueGroup struct {
	ID     string                   `json:"id"`
	Title  string                   `json:"title"`
	Status string                   `json:"status"`
	Error  string                   `json:"error"`
	Files  []historyParityQueueFile `json:"files"`
}

func historyParityDecode(t *testing.T, value any, out any) {
	t.Helper()
	data, e := json.Marshal(value)
	if e != nil {
		t.Fatal(e)
	}
	if e = json.Unmarshal(data, out); e != nil {
		t.Fatalf("decode history response: %s: %v", data, e)
	}
}

func historyParityReadPage(t *testing.T, a *App, query string) historyParityPageResult {
	t.Helper()
	// These fixtures assert the original per-row capability checks; the HTTP
	// default defers them for latency and callers opt in with checked.
	if !strings.Contains(query, "capabilities=") {
		if query != "" {
			query += "&"
		}
		query += "capabilities=checked"
	}
	out, e := a.transferHistoryAPI(httptest.NewRequest("GET", "/history/transfers?"+query, nil), "transfers")
	if e != nil {
		t.Fatal(e)
	}
	var page historyParityPageResult
	historyParityDecode(t, out, &page)
	return page
}

func historyParityReadQueue(t *testing.T, a *App) []historyParityQueueGroup {
	t.Helper()
	out, e := a.transferHistoryAPI(httptest.NewRequest("GET", "/history/transfers/queue", nil), "transfers/queue")
	if e != nil {
		t.Fatal(e)
	}
	var queue struct {
		Groups []historyParityQueueGroup `json:"groups"`
	}
	historyParityDecode(t, out, &queue)
	return queue.Groups
}

// The durable-record projection also has to support plans created by earlier
// versions. Jobs are not run here: every file is an isolated synthetic source.
func historyParityPlan(t *testing.T, a *App, source, target, key, title, jobState, fileState string, names ...string) (ImportPlan, Job) {
	t.Helper()
	ctx := context.Background()
	plan := ImportPlan{ID: "parity-plan-" + key, WorkflowID: "parity-wf-" + key, RootID: "root", State: "queued", CreatedAt: now(), Mode: "copy", Media: catalog.Media{ID: 123, MediaType: "movie", Title: title, Year: 2024}}
	for index, name := range names {
		path := filepath.Join(source, key, name)
		content := []byte("isolated history parity fixture " + key + name)
		importWrite(t, path, content)
		plan.Files = append(plan.Files, PlanFile{ID: fmt.Sprintf("%s-file-%d", key, index), Source: path, Target: filepath.Join(target, key, name), Method: "copy", Status: fileState, Size: int64(len(content))})
	}
	if e := a.Store.Put(ctx, "import_plan", plan.ID, plan); e != nil {
		t.Fatal(e)
	}
	job, e := a.enqueue(ctx, "import", map[string]any{"id": plan.ID}, plan.WorkflowID)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = a.Store.DB.Exec(`UPDATE jobs SET state=?,error_message=? WHERE id=?`, jobState, "", job.ID); e != nil {
		t.Fatal(e)
	}
	job.State = jobState
	tx, e := a.Store.DB.BeginTx(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	var mpErr error
	if jobState == "succeeded" || jobState == "failed" {
		for _, file := range plan.Files {
			if mpErr = writeTransferHistoryMPTx(ctx, tx, transferHistoryMPInput{Plan: plan, File: file, Job: job, Success: jobState == "succeeded"}); mpErr != nil {
				break
			}
		}
	}
	if e = mpErr; e != nil {
		tx.Rollback()
		t.Fatal(e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	return plan, job
}

func TestHistoryParityV031SupportsThousandRowPages(t *testing.T) {
	a, source, target := importTestApp(t)
	ctx := context.Background()
	plan := ImportPlan{ID: "thousand-row-history", WorkflowID: "thousand-row-wf", Media: catalog.Media{ID: 124, MediaType: "tv", Title: "分页合成样本"}, State: "complete", CreatedAt: now(), Mode: "copy"}
	for index := 0; index < 1005; index++ {
		plan.Files = append(plan.Files, PlanFile{ID: fmt.Sprintf("page-file-%04d", index), Source: filepath.Join(source, fmt.Sprintf("page-%04d.mkv", index)), Target: filepath.Join(target, fmt.Sprintf("page-%04d.mkv", index)), Status: "imported", Season: 1, Episodes: []int{index + 1}})
	}
	if e := a.Store.Put(ctx, "import_plan", plan.ID, plan); e != nil {
		t.Fatal(e)
	}
	job, e := a.enqueue(ctx, "import", map[string]string{"id": plan.ID}, plan.WorkflowID)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = a.Store.DB.Exec(`UPDATE jobs SET state='succeeded' WHERE id=?`, job.ID); e != nil {
		t.Fatal(e)
	}
	job.State = "succeeded"
	mpTx, e := a.Store.DB.BeginTx(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	for _, file := range plan.Files {
		if e = writeTransferHistoryMPTx(ctx, mpTx, transferHistoryMPInput{Plan: plan, File: file, Job: job, Success: true}); e != nil {
			mpTx.Rollback()
			t.Fatal(e)
		}
	}
	if e = mpTx.Commit(); e != nil {
		t.Fatal(e)
	}
	first := historyParityReadPage(t, a, "page=1&page_size=1000")
	second := historyParityReadPage(t, a, "page=2&page_size=1000")
	if first.Total != 1005 || first.PageSize != 1000 || len(first.Items) != 1000 || second.Total != 1005 || second.Page != 2 || second.PageSize != 1000 || len(second.Items) != 5 {
		t.Fatalf("wrong large-page boundaries: first=%d/%d size=%d second=%d/%d size=%d", len(first.Items), first.Total, first.PageSize, len(second.Items), second.Total, second.PageSize)
	}
	if outside := historyParityReadPage(t, a, "page=3&page_size=1000&q=page-"); outside.Total != 1005 || outside.Page != 3 || len(outside.Items) != 0 {
		t.Fatalf("empty page must still report the matching total: %+v", outside)
	}
	if none := historyParityReadPage(t, a, "q=does-not-exist"); none.Total != 0 || len(none.Items) != 0 {
		t.Fatalf("no-match search must report an empty first page: %+v", none)
	}
	seen := map[string]bool{}
	for i, item := range append(first.Items, second.Items...) {
		if want := fmt.Sprintf("page-file-%04d", 1004-i); item.FileID != want {
			t.Fatalf("page order changed at %d: got %s, want %s", i, item.FileID, want)
		}
		if seen[item.ID] {
			t.Fatalf("overlapping pages repeated %s", item.ID)
		}
		seen[item.ID] = true
	}
	if len(seen) != 1005 {
		t.Fatal("page boundary lost a record", len(seen))
	}
}

func TestHistoryParityV031ChineseStatusAndOriginalWildcards(t *testing.T) {
	a, source, target := importTestApp(t)
	historyParityPlan(t, a, source, target, "literal", "百分号下划线样本", "succeeded", "imported", "Release%_A.mkv")
	historyParityPlan(t, a, source, target, "near", "普通样本", "succeeded", "imported", "ReleaseXXA.mkv")
	historyParityPlan(t, a, source, target, "one", "第一集样本", "succeeded", "imported", "Show.2024.E01.mkv")
	historyParityPlan(t, a, source, target, "eleven", "第十一集样本", "succeeded", "imported", "Show.2024.E11.mkv")
	historyParityPlan(t, a, source, target, "three-digits", "三位集号样本", "succeeded", "imported", "Show.2024.E001.mkv")
	failed, _ := historyParityPlan(t, a, source, target, "failed", "失败样本", "failed", "ready", "Broken.mkv")
	_, _ = historyParityPlan(t, a, source, target, "pending", "等待样本", "queued", "ready", "Waiting.mkv")
	for _, test := range []struct {
		query string
		want  []string
	}{
		{"%", []string{"literal-file-0"}},
		{"_A.mkv", []string{"literal-file-0"}},
		{"%_", []string{"literal-file-0"}},
		{"*Show*E?1.mkv", []string{"eleven-file-0", "one-file-0"}},
		{"*Release*", []string{"literal-file-0", "near-file-0"}},
		{"成功", []string{"eleven-file-0", "literal-file-0", "near-file-0", "one-file-0", "three-digits-file-0"}},
		{"失败", []string{failed.Files[0].ID}},
	} {
		t.Run(test.query, func(t *testing.T) {
			page := historyParityReadPage(t, a, url.Values{"q": {test.query}, "page_size": {"1000"}}.Encode())
			var ids []string
			for _, item := range page.Items {
				id := item.FileID
				if id == "" {
					id = item.ID
				}
				ids = append(ids, id)
			}
			sort.Strings(ids)
			if page.Total != len(test.want) || !reflect.DeepEqual(ids, test.want) {
				t.Fatalf("search %q matched wrong records: total=%d ids=%v want=%v", test.query, page.Total, ids, test.want)
			}
		})
	}
	page := historyParityReadPage(t, a, "status=pending")
	if page.Total != 0 || len(page.Items) != 0 {
		t.Fatalf("MoviePilot single-table history has no pending rows: %+v", page)
	}
}

func TestHistoryParityV031QueueRetainsTerminalFilesUntilRelatedGroupEnds(t *testing.T) {
	a, source, target := importTestApp(t)
	ctx := context.Background()
	want := map[string]Job{}
	for _, state := range []string{"queued", "running", "retry_wait", "waiting_paused", "failed", "succeeded", "cancelled"} {
		fileState := "ready"
		if state == "succeeded" {
			fileState = "imported"
		}
		_, job := historyParityPlan(t, a, source, target, state, state+"媒体", state, fileState, state+".mkv")
		if state == "failed" {
			if _, e := a.Store.DB.Exec(`UPDATE jobs SET error_message='synthetic full disk' WHERE id=?`, job.ID); e != nil {
				t.Fatal(e)
			}
		}
		switch state {
		case "queued", "running", "retry_wait", "waiting_paused", "succeeded", "failed":
			want[job.ID] = job
		}
	}
	for _, kind := range []string{"download", "scrape", "fnos_sync", "library_scan"} {
		if _, e := a.enqueue(ctx, kind, map[string]string{"id": "unrelated-" + kind}, "other-workflow"); e != nil {
			t.Fatal(e)
		}
	}
	groups := historyParityReadQueue(t, a)
	if len(groups) != len(want) {
		t.Fatalf("queue did not contain exactly the active import jobs: got=%d want=%d", len(groups), len(want))
	}
	for _, group := range groups {
		job, ok := want[group.ID]
		if !ok || group.Status != job.State || len(group.Files) != 1 {
			t.Fatalf("queue disguised job state or mixed jobs: %+v", group)
		}
		file := group.Files[0]
		if file.JobID != job.ID || file.JobState != job.State || file.Size <= 0 || file.Source == "" || file.Target == "" || file.CanCancel != (job.State != "failed" && job.State != "succeeded") {
			t.Fatalf("per-file queue facts lost: %+v job=%+v", file, job)
		}
	}
	for _, job := range want {
		if job.State == "failed" || job.State == "succeeded" {
			continue
		}
		if _, e := a.Store.DB.Exec(`UPDATE jobs SET state='cancelled' WHERE id=?`, job.ID); e != nil {
			t.Fatal(e)
		}
	}
	if groups = historyParityReadQueue(t, a); len(groups) != 0 {
		t.Fatalf("queue retained jobs after all active imports ended: %+v", groups)
	}
	history := historyParityReadPage(t, a, "")
	if history.Total != 2 {
		t.Fatalf("MP single-table history must keep one row per source: %+v", history)
	}
	failedSeen, successSeen := false, false
	for _, item := range history.Items {
		if item.Status == "failed" {
			failedSeen = true
		}
		if item.Status == "success" {
			successSeen = true
		}
	}
	if !failedSeen || !successSeen {
		t.Fatalf("terminal outcomes lost: %+v", history.Items)
	}
}

func TestHistoryParityV031QueueCancellationIsExactAndPreservesFiles(t *testing.T) {
	a, source, target := importTestApp(t)
	ctx := context.Background()
	selected, selectedJob := historyParityPlan(t, a, source, target, "selected", "选中文件", "queued", "ready", "Selected.mkv")
	other, otherJob := historyParityPlan(t, a, source, target, "other", "其他文件", "running", "ready", "Other.mkv")
	multi, multiJob := historyParityPlan(t, a, source, target, "multi", "旧批量文件", "queued", "ready", "First.mkv", "Second.mkv")
	finished, finishedJob := historyParityPlan(t, a, source, target, "finished", "已完成文件", "succeeded", "imported", "Finished.mkv")
	scrapeJob, e := a.enqueue(ctx, "scrape", map[string]string{"id": "unrelated-scrape"}, "other-workflow")
	if e != nil {
		t.Fatal(e)
	}
	for index, plan := range []ImportPlan{selected, other, multi, finished} {
		if _, e = a.Store.DB.Exec(`INSERT INTO reservations VALUES(?,?,?,?)`, fmt.Sprintf("movie:%d", 2000+index), 0, 0, plan.ID); e != nil {
			t.Fatal(e)
		}
		for _, file := range plan.Files {
			importWrite(t, file.Target, []byte("existing isolated target "+file.ID))
		}
	}
	before := map[string][]byte{}
	for _, plan := range []ImportPlan{selected, other, multi, finished} {
		for _, file := range plan.Files {
			for _, path := range []string{file.Source, file.Target} {
				before[path], e = os.ReadFile(path)
				if e != nil {
					t.Fatal(e)
				}
			}
		}
	}
	out, e := a.transferHistoryAPI(httptest.NewRequest("POST", "/history/transfers/queue/"+selected.Files[0].ID+"/cancel", nil), "transfers/queue/"+selected.Files[0].ID+"/cancel")
	if e != nil || out.(map[string]bool)["cancelled"] != true {
		t.Fatalf("single-file cancel failed: %+v %v", out, e)
	}
	for key, code := range map[string]string{selected.Files[0].ID: "QUEUE_FILE_FINISHED", finished.Files[0].ID: "QUEUE_FILE_FINISHED"} {
		if _, e = a.cancelOrganizeQueueFile(ctx, key); fileCode(e) != code {
			t.Fatalf("unsafe/repeated cancel %s: got=%v want=%s", key, e, code)
		}
	}
	if _, err := a.cancelOrganizeQueueFile(ctx, multi.Files[0].ID); err != nil {
		t.Fatal(err)
	}
	var marked int
	if err := a.Store.DB.QueryRow(`SELECT COUNT(*) FROM organize_cancel WHERE id IN (?,?)`, multiJob.ID+"/"+multi.Files[0].ID, multiJob.ID+"/"+multi.Files[1].ID).Scan(&marked); err != nil || marked != 1 {
		t.Fatalf("cancel must select exactly one file: count=%d err=%v", marked, err)
	}
	for id, expected := range map[string]string{selectedJob.ID: "cancelled", otherJob.ID: "running", multiJob.ID: "queued", finishedJob.ID: "succeeded", scrapeJob.ID: "queued"} {
		job, e := scanJob(a.Store.DB.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=?`, id))
		if e != nil || job.State != expected {
			t.Fatalf("cancel touched unrelated job: %s state=%s err=%v want=%s", id, job.State, e, expected)
		}
		if id == selectedJob.ID && job.Generation != 1 {
			t.Fatalf("cancel did not invalidate worker lease: %+v", job)
		}
	}
	for _, plan := range []ImportPlan{selected, other, multi, finished} {
		var count int
		if e = a.Store.DB.QueryRow(`SELECT COUNT(*) FROM reservations WHERE intent_id=?`, plan.ID).Scan(&count); e != nil {
			t.Fatal(e)
		}
		wantCount := 1
		if plan.ID == selected.ID {
			wantCount = 0
		}
		if count != wantCount {
			t.Fatalf("cancel released wrong reservation: %s count=%d want=%d", plan.ID, count, wantCount)
		}
	}
	for path, old := range before {
		current, e := os.ReadFile(path)
		if e != nil || !bytes.Equal(old, current) {
			t.Fatalf("cancel changed source/target bytes: %s %v", path, e)
		}
	}
}

func TestHistoryParityV031QueueExcludesUnsubmittedPlanFiles(t *testing.T) {
	a, source, target := importTestApp(t)
	ctx := context.Background()
	plan, job := historyParityPlan(t, a, source, target, "selection", "部分提交的旧计划", "queued", "ready", "Selected.mkv", "NotSubmitted.mkv")
	payload, e := json.Marshal(map[string]any{"id": plan.ID, "file_ids": []string{plan.Files[0].ID}})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = a.Store.DB.Exec(`UPDATE jobs SET payload=? WHERE id=?`, payload, job.ID); e != nil {
		t.Fatal(e)
	}
	// Existing history correctly includes only the actually selected file. The
	// queue must use the same execution boundary rather than the entire preview.
	history := historyParityReadPage(t, a, "")
	if history.Total != 0 {
		t.Fatalf("queued work must not appear in MP history: %+v", history)
	}
	groups := historyParityReadQueue(t, a)
	if len(groups) != 1 || len(groups[0].Files) != 1 || groups[0].Files[0].ID != plan.Files[0].ID {
		t.Fatalf("unsubmitted preview files appeared as queue tasks: %+v", groups)
	}
	if _, e = a.cancelOrganizeQueueFile(ctx, plan.Files[0].ID); e != nil {
		t.Fatal(e)
	}
	if groups := historyParityReadQueue(t, a); len(groups) != 0 {
		t.Fatal("cancelled member still visible")
	}
}

func TestHistoryParityV031CancelReleasesOnlyActualIntentReservation(t *testing.T) {
	a, source, target := importTestApp(t)
	ctx := context.Background()
	plan, job := historyParityPlan(t, a, source, target, "intent-owner", "带下载上下文的整理", "queued", "ready", "Owned.mkv")
	plan.IntentID = "download-intent-owner"
	if e := a.Store.Put(ctx, "import_plan", plan.ID, plan); e != nil {
		t.Fatal(e)
	}
	intent := Intent{ID: plan.IntentID, WorkflowID: plan.WorkflowID, Media: plan.Media, State: "importing", RootID: "root", ImportPlanID: plan.ID, CreatedAt: now()}
	if e := a.Store.Put(ctx, "intent", intent.ID, intent); e != nil {
		t.Fatal(e)
	}
	for _, owner := range []struct{ media, id string }{{mediaKey(plan.Media), plan.IntentID}, {"movie:8002", "unrelated-intent"}} {
		if _, e := a.Store.DB.Exec(`INSERT INTO reservations VALUES(?,?,?,?)`, owner.media, 0, 0, owner.id); e != nil {
			t.Fatal(e)
		}
	}
	if _, e := a.cancelOrganizeQueueFile(ctx, plan.Files[0].ID); e != nil {
		t.Fatal(e)
	}
	var selected, unrelated int
	if e := a.Store.DB.QueryRow(`SELECT COUNT(*) FROM reservations WHERE intent_id=?`, plan.IntentID).Scan(&selected); e != nil {
		t.Fatal(e)
	}
	if e := a.Store.DB.QueryRow(`SELECT COUNT(*) FROM reservations WHERE intent_id='unrelated-intent'`).Scan(&unrelated); e != nil {
		t.Fatal(e)
	}
	if selected != 0 || unrelated != 1 {
		t.Fatalf("cancel left its actual download-intent slot occupied or released another intent: selected=%d unrelated=%d job=%s", selected, unrelated, job.ID)
	}
}

func TestHistoryParityV031QueueShowsActiveRetryAndKeepsOtherSelectionInHistory(t *testing.T) {
	a, source, target := importTestApp(t)
	ctx := context.Background()
	plan, first := historyParityPlan(t, a, source, target, "separate", "同一计划分别提交", "failed", "ready", "One.mkv", "Two.mkv", "NeverSubmitted.mkv")
	firstPayload, e := json.Marshal(map[string]any{"id": plan.ID, "file_ids": []string{plan.Files[0].ID}})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = a.Store.DB.Exec(`UPDATE jobs SET payload=?,created_at='2026-10-15T10:00:00.000000001Z' WHERE id=?`, firstPayload, first.ID); e != nil {
		t.Fatal(e)
	}
	second, e := a.enqueue(ctx, "import", map[string]any{"id": plan.ID, "file_ids": []string{plan.Files[1].ID}}, plan.WorkflowID)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = a.Store.DB.Exec(`UPDATE jobs SET state='failed',created_at='2026-10-15T10:00:00.000000002Z',error_message='only second file failed' WHERE id=?`, second.ID); e != nil {
		t.Fatal(e)
	}
	second.State, second.ErrorMessage = "failed", "only second file failed"
	if _, e = a.Store.DB.Exec(`DELETE FROM transferhistory WHERE src=? OR src=?`, plan.Files[0].Source, plan.Files[2].Source); e != nil {
		t.Fatal(e)
	}
	tx, e := a.Store.DB.BeginTx(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	if e = writeTransferHistoryMPTx(ctx, tx, transferHistoryMPInput{Plan: plan, File: plan.Files[1], Job: second, Success: false, Message: "only second file failed"}); e != nil {
		tx.Rollback()
		t.Fatal(e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	retry, e := a.enqueue(ctx, "import", map[string]any{"id": plan.ID, "file_ids": []string{plan.Files[0].ID}}, plan.WorkflowID)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = a.Store.DB.Exec(`UPDATE jobs SET state='running',created_at='2026-10-15T10:00:00.000000003Z' WHERE id=?`, retry.ID); e != nil {
		t.Fatal(e)
	}
	files := map[string]historyParityQueueFile{}
	for _, group := range historyParityReadQueue(t, a) {
		for _, file := range group.Files {
			if _, exists := files[file.ID]; exists {
				t.Fatalf("older retry duplicated a queue file: %+v", file)
			}
			files[file.ID] = file
		}
	}
	if len(files) != 1 || files[plan.Files[0].ID].JobID != retry.ID || files[plan.Files[0].ID].JobState != "running" {
		t.Fatalf("queue lost the active retry or included an ended selection: %+v", files)
	}
	history := historyParityReadPage(t, a, "status=failed")
	if history.Total != 1 || history.Items[0].FileID != plan.Files[1].ID || history.Items[0].JobID != second.ID {
		t.Fatalf("failed selection did not remain in history: %+v", history)
	}
}
