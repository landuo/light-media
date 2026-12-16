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
	rows, err := a.Store.reader().QueryContext(ctx, `SELECT id,payload FROM plugin_record WHERE kind='subscription_history' ORDER BY updated_at DESC,id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []json.RawMessage{}
	for rows.Next() {
		var id string
		var sealed []byte
		if err := rows.Scan(&id, &sealed); err != nil {
			return nil, err
		}
		raw, err := a.pluginStore.unseal("subscription_history", "system", id, sealed)
		if err != nil {
			return nil, err
		}
		var header struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(raw, &header) != nil {
			return nil, subscriptionHistoryError()
		}
		if kind != "" && header.Type != kind {
			continue
		}
		out = append(out, raw)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	offset := (page - 1) * count
	if offset >= len(out) {
		return []json.RawMessage{}, nil
	}
	end := offset + count
	if end > len(out) {
		end = len(out)
	}
	return out[offset:end], nil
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
