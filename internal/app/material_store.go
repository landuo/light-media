package app

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"time"

	"light-media/internal/metainfo"
)

const materialPurpose = "core_download"

type materialInfo struct {
	Magnet    bool   `json:"magnet,omitempty"`
	Ref       string `json:"ref"`
	Hash      string `json:"hash"`
	Digest    string `json:"sha256"`
	Purpose   string `json:"purpose"`
	Size      int    `json:"size"`
	Pinned    bool   `json:"pinned"`
	ExpiresAt string `json:"expires_at,omitempty"`
	CreatedAt string `json:"created_at"`
}

func (a *App) materialBudget() int64 {
	n := a.Settings().MaterialMaxMiB
	if n == 0 {
		n = 256
	}
	return int64(n) << 20
}
func (a *App) materialAEAD() (cipher.AEAD, error) {
	block, e := aes.NewCipher(a.Store.key)
	if e != nil {
		return nil, e
	}
	return cipher.NewGCM(block)
}

// Archive original bytes, including private tracker data, only as authenticated
// ciphertext. A reference is opaque and is never a URL or a filesystem path.
func (a *App) persistMaterial(ctx context.Context, raw []byte, hash string) (string, error) {
	return a.persistDownloadMaterial(ctx, raw, hash, false)
}

func (a *App) persistDownloadMaterial(ctx context.Context, raw []byte, hash string, magnet bool) (string, error) {
	if len(raw) == 0 || len(raw) > 32<<20 {
		return "", bad("INVALID_MATERIAL", "种子材料超过允许大小")
	}
	identity, e := downloadMaterialHash(raw, magnet)
	if e != nil || identity != hash {
		return "", bad("INVALID_MATERIAL", "种子原始材料与稳定标识不符")
	}
	a.materialMu.Lock()
	defer a.materialMu.Unlock()
	tx, e := a.Store.DB.BeginTx(ctx, nil)
	if e != nil {
		return "", e
	}
	defer tx.Rollback()
	ref, e := a.persistVerifiedMaterialTx(ctx, tx, raw, identity, magnet)
	if e != nil {
		return "", e
	}
	return ref, tx.Commit()
}

// The caller verifies the metainfo identity and holds the archive lock for the
// lifetime of the transaction. The same archive backs previews and recovered
// pre-archive downloads.
func (a *App) persistVerifiedMaterialTx(ctx context.Context, tx *sql.Tx, raw []byte, hash string, magnet bool) (string, error) {
	digest := sha256.Sum256(raw)
	mac := hmac.New(sha256.New, a.Store.key)
	mac.Write([]byte("torrent-material-v1:"))
	mac.Write(digest[:])
	ref := "mat_" + hex.EncodeToString(mac.Sum(nil))
	var previous []byte
	e := tx.QueryRowContext(ctx, `SELECT payload FROM material WHERE id=?`, ref).Scan(&previous)
	if e == nil {
		var info materialInfo
		if json.Unmarshal(previous, &info) != nil || info.Ref != ref || info.Purpose != materialPurpose || info.Size != len(raw) || info.Hash != hash || info.Digest != hex.EncodeToString(digest[:]) || info.Magnet != magnet {
			return "", bad("MATERIAL_CORRUPT", "已有材料归档无法核对")
		}
		var sealed []byte
		if e = tx.QueryRowContext(ctx, `SELECT payload FROM material_blob WHERE id=?`, ref).Scan(&sealed); errors.Is(e, sql.ErrNoRows) {
			return "", bad("MATERIAL_UNAVAILABLE", "材料归档缺失，需人工核对")
		} else if e != nil {
			return "", e
		}
		aead, err := a.materialAEAD()
		if err != nil {
			return "", err
		}
		if len(sealed) != len(raw)+aead.NonceSize()+aead.Overhead() {
			return "", bad("MATERIAL_CORRUPT", "已有材料归档大小不符")
		}
		original, err := aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], []byte("light-media/material/v1/"+ref))
		if err != nil || !bytes.Equal(original, raw) {
			return "", bad("MATERIAL_CORRUPT", "已有材料归档完整性校验失败")
		}
		if !info.Pinned {
			info.ExpiresAt = time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339Nano)
			if e = txPut(ctx, tx, "material_info", ref, info); e != nil {
				return "", e
			}
		}
		return ref, nil
	}
	if !errors.Is(e, sql.ErrNoRows) {
		return "", e
	}
	if e = cleanupMaterialOrphansTx(ctx, tx); e != nil {
		return "", e
	}
	aead, e := a.materialAEAD()
	if e != nil {
		return "", e
	}
	nonce := make([]byte, aead.NonceSize())
	if _, e = io.ReadFull(rand.Reader, nonce); e != nil {
		return "", e
	}
	sealed := aead.Seal(nonce, nonce, raw, []byte("light-media/material/v1/"+ref))
	var used int64
	if e = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(length(payload)),0) FROM material_blob WHERE 1=1`).Scan(&used); e != nil {
		return "", e
	}
	if used+int64(len(sealed)) > a.materialBudget() {
		return "", bad("MATERIAL_ARCHIVE_FULL", "加密种子归档达到上限，请在设置提高归档容量；在用材料未删除")
	}
	info := materialInfo{Ref: ref, Hash: hash, Digest: hex.EncodeToString(digest[:]), Purpose: materialPurpose, Size: len(raw), Magnet: magnet, CreatedAt: now(), ExpiresAt: time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339Nano)}
	if e = txPut(ctx, tx, "material_info", ref, info); e != nil {
		return "", e
	}
	if _, e = tx.ExecContext(ctx, recordInsertSQL("material_blob", recordTableForKind("material_blob")), ref, sealed, now()); e != nil {
		return "", e
	}
	return ref, nil
}

func cleanupMaterialOrphansTx(ctx context.Context, tx *sql.Tx) error {
	rows, e := tx.QueryContext(ctx, `SELECT id FROM material WHERE json_extract(payload,'$.pinned')=0 AND json_extract(payload,'$.expires_at')<? LIMIT 4096`, now())
	if e != nil {
		return e
	}
	var expired []string
	for rows.Next() {
		var key string
		if e = rows.Scan(&key); e != nil {
			rows.Close()
			return e
		}
		expired = append(expired, key)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return e
	}
	for _, key := range expired {
		if _, e = tx.ExecContext(ctx, `DELETE FROM material WHERE id=?`, key); e != nil {
			return e
		}
	}
	// Earlier cleanups deleted the metadata but left the encrypted blob behind,
	// permanently consuming the archive budget. Drop both new and historical
	// blob orphans in the same transaction.
	if _, e = tx.ExecContext(ctx, `DELETE FROM material_blob WHERE NOT EXISTS (SELECT 1 FROM material WHERE material.id=material_blob.id)`); e != nil {
		return e
	}
	return nil
}

func (a *App) cleanupMaterialOrphans(ctx context.Context) error {
	a.materialMu.Lock()
	defer a.materialMu.Unlock()
	tx, e := a.Store.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if e = cleanupMaterialOrphansTx(ctx, tx); e != nil {
		return e
	}
	return tx.Commit()
}

func pinMaterialTx(ctx context.Context, tx *sql.Tx, ref, hash string) error {
	if ref == "" {
		return nil
	} // Existing validation fixtures and pre-archive records.
	var raw []byte
	if e := tx.QueryRowContext(ctx, `SELECT payload FROM material WHERE id=?`, ref).Scan(&raw); e != nil {
		return bad("MATERIAL_UNAVAILABLE", "原种子材料归档不存在，请重新预览")
	}
	var info materialInfo
	if json.Unmarshal(raw, &info) != nil || info.Ref != ref || info.Hash != hash || info.Purpose != materialPurpose {
		return bad("MATERIAL_CORRUPT", "材料归档身份不符，请重新预览")
	}
	if !info.Pinned {
		expires, e := time.Parse(time.RFC3339Nano, info.ExpiresAt)
		if e != nil || time.Now().After(expires) {
			return bad("MATERIAL_EXPIRED", "未确认的材料归档已过期，请重新预览")
		}
	}
	var count int
	if e := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM material_blob WHERE id=?`, ref).Scan(&count); e != nil {
		return e
	}
	if count != 1 {
		return bad("MATERIAL_UNAVAILABLE", "原种子材料已不可用")
	}
	if info.Pinned && info.ExpiresAt == "" {
		return nil
	}
	info.Pinned = true
	info.ExpiresAt = ""
	return txPut(ctx, tx, "material_info", ref, info)
}

// resolveMaterial is an internal core capability. P1 must put permission checks
// around its host resolver; this function has no HTTP or plugin passthrough.
func (a *App) resolveMaterial(ctx context.Context, ref, purpose string) ([]byte, error) {
	return a.resolveDownloadMaterial(ctx, ref, purpose, false)
}

func (a *App) resolveDownloadMaterial(ctx context.Context, ref, purpose string, magnet bool) ([]byte, error) {
	if purpose != materialPurpose || len(ref) != 68 || ref[:4] != "mat_" {
		return nil, bad("INVALID_MATERIAL_REF", "材料引用或用途无效")
	}
	var info materialInfo
	if e := a.Store.Get(ctx, "material_info", ref, &info); e != nil {
		return nil, bad("MATERIAL_UNAVAILABLE", "受保护的原种子材料不可用")
	}
	if info.Ref != ref || info.Purpose != purpose || info.Magnet != magnet {
		return nil, bad("MATERIAL_CORRUPT", "材料引用无法核对")
	}
	if !info.Pinned {
		expires, e := time.Parse(time.RFC3339Nano, info.ExpiresAt)
		if e != nil || time.Now().After(expires) {
			return nil, bad("MATERIAL_EXPIRED", "未确认的种子材料引用已过期")
		}
	}
	var sealed []byte
	if e := a.Store.DB.QueryRowContext(ctx, `SELECT payload FROM material_blob WHERE id=?`, ref).Scan(&sealed); e != nil {
		return nil, bad("MATERIAL_UNAVAILABLE", "受保护的原种子材料不可用")
	}
	aead, e := a.materialAEAD()
	if e != nil {
		return nil, e
	}
	if len(sealed) < aead.NonceSize()+aead.Overhead() || len(sealed) > 32<<20+aead.NonceSize()+aead.Overhead() {
		return nil, bad("MATERIAL_CORRUPT", "种子材料归档大小无效")
	}
	raw, e := aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], []byte("light-media/material/v1/"+ref))
	if e != nil {
		return nil, bad("MATERIAL_CORRUPT", "种子材料完整性校验失败")
	}
	digest := sha256.Sum256(raw)
	identity, e := downloadMaterialHash(raw, magnet)
	if e != nil || identity != info.Hash || hex.EncodeToString(digest[:]) != info.Digest {
		return nil, bad("MATERIAL_CORRUPT", "种子材料身份不一致")
	}
	return raw, nil
}

func downloadMaterialHash(raw []byte, magnet bool) (string, error) {
	if magnet {
		return metainfo.MagnetHash(string(raw))
	}
	material, err := metainfo.ParseMaterial(raw)
	return material.Hash, err
}

func (a *App) acceptDownload(ctx context.Context, in Intent, j Job) error {
	return a.acceptDownloadWithContext(ctx, in, j, nil)
}

func (a *App) acceptDownloadWithContext(ctx context.Context, in Intent, j Job, live *downloadContextSnapshot) error {
	source, e := a.loadDownloadContext(ctx, "intent", in.ID, in.Hash)
	if e != nil {
		return e
	}
	if live != nil {
		source = live
	}
	if e = verifyRSSMagnetContext(in, source); e != nil {
		return e
	}
	if e = verifyChatDownloadContext(in, source); e != nil {
		return e
	}
	tx, e := a.Store.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	fresh, e := standardBusinessFactIsNewTx(ctx, tx, domainEventID("download.accepted", in.ID))
	if e != nil {
		return e
	}
	if source != nil {
		if e = a.saveDownloadContextTx(ctx, tx, *source); e != nil {
			return e
		}
	}
	if e = a.saveSourceEpisodeSelectionTx(ctx, tx, in); e != nil {
		return e
	}
	if e = txPut(ctx, tx, "intent", in.ID, in); e != nil {
		return e
	}
	if e = a.acceptSubscriptionQualityTx(ctx, tx, in); e != nil {
		return e
	}
	event := DomainEvent{SchemaVersion: 1, EventID: domainEventID("download.accepted", in.ID), Type: "download.accepted", OccurredAt: now(), WorkflowID: in.WorkflowID, JobID: j.ID, MediaID: mediaKey(in.Media), IntentID: in.ID, Purpose: in.Purpose}
	snapshot := downloadAddedSnapshot{DownloadID: in.ID, DownloadKind: "intent", Hash: in.Hash, SiteID: in.SiteID, MediaType: in.Media.MediaType, TMDBID: in.Media.ID, HasContext: source != nil, HasHistory: true, Context: source}
	snapshot.MediaSource, snapshot.MediaID = in.Media.ProviderSource, in.Media.ProviderID
	if e = a.recordDownloadAddedTx(ctx, tx, event, snapshot); e != nil {
		return e
	}
	if in.LarkInbox != "" {
		return bad("PLUGIN_ADAPTER_UNAVAILABLE", "消息插件下载入口尚未适配")
	}
	if e = a.acceptAcquisitionChildTx(ctx, tx, j, in); e != nil {
		return e
	}
	if e = a.enqueueSubscriptionCompletionPreparationTx(ctx, tx, in); e != nil {
		return e
	}
	if e = tx.Commit(); e != nil {
		return e
	}
	if fresh && source != nil {
		// A sealed native post-Add receipt can finish a chat Add after
		// restart. An intent that only reconciled a pre-existing hash must
		// never invent a new Add, success notice or plugin callback.
		postAdd, _ := ctx.Value(sourcePostAddKey{}).(sourcePostAddReceipt)
		recovered := live == nil && (source.ChatOrigin != nil || source.RSSMagnet) && source.Original != nil &&
			sourcePostAddReceiptValid(postAdd, in) && postAdd.Mode == "new_hash" && postAdd.SourceReturned && postAdd.SourceError == ""
		if live != nil || recovered {
			dispatch := context.WithoutCancel(ctx)
			if err := a.postOriginalChatDownloadAdded(dispatch, source, in); err != nil {
				a.logOriginalPluginContext(dispatch, "ERROR", "chat_download_notification_failed", "下载已确认，飞书下载通知发送失败")
			}
			a.emitOriginalDownloadAdded(dispatch, in.Hash, source, source.OriginalDownloader)
		}
	}
	return nil
}
