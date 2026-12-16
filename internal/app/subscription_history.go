package app

import (
	"context"
	"encoding/json"
	"strings"
)

// subscriptionHistory lists the source-shaped history rows written when a
// subscription completes. The rows live sealed in plugin_record; no MP table is
// created any more.
func (a *App) subscriptionHistory(ctx context.Context, kind string, page, count int) ([]json.RawMessage, error) {
	if page < 1 {
		page = 1
	}
	if count < 1 || count > 100 {
		count = 30
	}
	switch kind {
	case "movie", "电影":
		kind = "电影"
	case "tv", "电视剧":
		kind = "电视剧"
	case "":
	default:
		return nil, bad("INVALID_HISTORY_TYPE", "订阅历史类型无效")
	}
	offset := (page - 1) * count
	out := []json.RawMessage{}
	readRows := func(id string, sealed []byte) (json.RawMessage, string, error) {
		raw, err := a.pluginStore.unseal("subscription_history", "system", id, sealed)
		if err != nil {
			return nil, "", err
		}
		var header struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(raw, &header) != nil {
			return nil, "", subscriptionHistoryError()
		}
		return raw, header.Type, nil
	}
	if kind == "" {
		rows, err := a.Store.reader().QueryContext(ctx, `SELECT id,payload FROM plugin_record WHERE kind='subscription_history' ORDER BY updated_at DESC,id DESC LIMIT ? OFFSET ?`, count, offset)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var sealed []byte
			if err = rows.Scan(&id, &sealed); err != nil {
				return nil, err
			}
			raw, _, err := readRows(id, sealed)
			if err != nil {
				return nil, err
			}
			out = append(out, raw)
		}
		return out, rows.Err()
	}
	// Filtered history has no plaintext type column; walk small batches and
	// stop once this page is full instead of unsealing the whole history.
	const batch = 128
	matched, scanned := 0, 0
	for len(out) < count {
		rows, err := a.Store.reader().QueryContext(ctx, `SELECT id,payload FROM plugin_record WHERE kind='subscription_history' ORDER BY updated_at DESC,id DESC LIMIT ? OFFSET ?`, batch, scanned)
		if err != nil {
			return nil, err
		}
		n := 0
		for rows.Next() {
			var id string
			var sealed []byte
			if err = rows.Scan(&id, &sealed); err != nil {
				rows.Close()
				return nil, err
			}
			n++
			raw, mediaType, err := readRows(id, sealed)
			if err != nil {
				rows.Close()
				return nil, err
			}
			if mediaType != kind {
				continue
			}
			if matched >= offset && len(out) < count {
				out = append(out, raw)
			}
			matched++
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		if n < batch {
			break
		}
		scanned += n
	}
	return out, nil
}

func subscriptionHistoryError() error {
	return bad("SUBSCRIPTION_HISTORY_CORRUPT", "订阅历史记录无法核对")
}

func (a *App) deleteSubscriptionHistory(ctx context.Context, id string) (any, error) {
	if strings.TrimSpace(id) == "" {
		return nil, bad("INVALID_HISTORY_ID", "订阅历史编号无效")
	}
	if _, err := a.Store.DB.ExecContext(ctx, `DELETE FROM plugin_record WHERE kind='subscription_history' AND id=?`, id); err != nil {
		return nil, err
	}
	return map[string]bool{"success": true}, nil
}
