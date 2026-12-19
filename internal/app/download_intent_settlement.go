package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// A download job that fails before any downloader mutation must not leave its
// intent in "planned" with a reservation. Subscription coverage treats that
// planned reservation as an in-flight acquisition, so the episode is never
// searched again, while a manual organize of the same episode exits with
// "影片或季集被其他任务占用". Settle only the no-effect shape: no module has
// started and the job is terminal. Any Add attempt, post-Add phase, chat
// settlement or acquisition batch keeps its own recovery path.
func (a *App) settleFailedDownloadIntent(ctx context.Context, job Job, message string) (bool, error) {
	var payload struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(job.Payload, &payload) != nil || payload.ID == "" {
		return false, nil
	}
	return a.settleUnsubmittedDownloadIntent(ctx, payload.ID, message)
}

func (a *App) settleUnsubmittedDownloadIntent(ctx context.Context, intentID, message string) (bool, error) {
	tx, err := a.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var in Intent
	err = qualityRecord(ctx, tx, "intent", intentID, &in)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if in.ID != intentID || in.State != "planned" || in.SourceModuleStarted || in.ChatDownload || in.SubscriptionAcquisition != "" {
		return false, nil
	}
	var active bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE kind IN ('download','lark_download','subscription_download')
 AND json_extract(payload,'$.id')=? AND state IN ('queued','running','retry_wait','waiting_paused'))`, intentID).Scan(&active); err != nil {
		return false, err
	}
	if active {
		return false, nil
	}
	var code, detail string
	err = tx.QueryRowContext(ctx, `SELECT error_code,error_message FROM jobs WHERE kind IN ('download','lark_download','subscription_download')
 AND json_extract(payload,'$.id')=? AND state='failed' ORDER BY updated_at DESC, id DESC LIMIT 1`, intentID).Scan(&code, &detail)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if code == "REVIEW_DOWNLOAD_REJECTED" || code == "REVIEW_SUBSCRIPTION_DOWNLOAD_REJECTED" {
		// Existing chat/download settlement reads the planned state after a
		// known no-effect Add refusal. Do not turn those historical rows into a
		// different terminal shape from this cleanup path.
		return false, nil
	}
	if message == "" {
		message = detail
	}
	if message == "" {
		message = "下载任务失败，已释放季集占用"
	}
	in.State, in.Error, in.UpdatedAt = "failed", a.clean(message), now()
	if err = txPut(ctx, tx, "intent", in.ID, in); err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM reservations WHERE intent_id=?`, in.ID); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// settleStaleDownloadIntents recovers intents left by an older host or a crash
// between job failure and settlement. A reservation is only released when its
// download job is already terminally failed and no active download job exists.
func (a *App) settleStaleDownloadIntents(ctx context.Context) (int, error) {
	rows, err := a.Store.DB.QueryContext(ctx, `SELECT uid FROM downloadhistory WHERE record_kind='intent'
 AND json_extract(payload,'$.state')='planned'
 AND COALESCE(json_extract(payload,'$.source_module_started'),0)=0
 AND COALESCE(json_extract(payload,'$.chat_download'),0)=0
 AND COALESCE(json_extract(payload,'$.subscription_acquisition'),'')=''`)
	if err != nil {
		return 0, err
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	settled := 0
	for _, id := range ids {
		ok, e := a.settleUnsubmittedDownloadIntent(ctx, id, "")
		if e != nil {
			return settled, e
		}
		if ok {
			settled++
		}
	}
	return settled, nil
}
