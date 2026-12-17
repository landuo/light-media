package app

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"light-media/internal/catalog"
)

const transferHistoryMPColumns = `id,src,
COALESCE(CASE WHEN json_valid(src_fileitem) THEN json_extract(src_fileitem,'$.plan_id') END,''),
COALESCE(CASE WHEN json_valid(src_fileitem) THEN json_extract(src_fileitem,'$.file_id') END,''),
COALESCE(CASE WHEN json_valid(src_fileitem) THEN json_extract(src_fileitem,'$.asset_id') END,''),
COALESCE(CASE WHEN json_valid(src_fileitem) THEN json_extract(src_fileitem,'$.job_id') END,''),
COALESCE(CASE WHEN json_valid(src_fileitem) THEN json_extract(src_fileitem,'$.size') END,0),
dest,mode,type,category,title,year,
tmdbid,media_source,media_id,seasons,episodes,status,errmsg,date,episode_group`

type transferHistoryMPRow struct {
	ID           int64
	Src          string
	PlanID       string
	FileID       string
	AssetID      string
	JobID        string
	Size         int64
	Dest         sql.NullString
	Mode         sql.NullString
	Type         sql.NullString
	Category     sql.NullString
	Title        sql.NullString
	Year         sql.NullString
	TMDBID       sql.NullInt64
	MediaSource  sql.NullString
	MediaID      sql.NullString
	Seasons      sql.NullString
	Episodes     sql.NullString
	Status       int
	Errmsg       sql.NullString
	Date         string
	EpisodeGroup sql.NullString
}

func transferHistoryMPEpisodeRange(text string) []int {
	if text == "" {
		return nil
	}
	parts := strings.SplitN(text, "-", 2)
	parse := func(value string) int {
		value = strings.TrimPrefix(strings.TrimSpace(value), "E")
		number, _ := strconv.Atoi(value)
		return number
	}
	first := parse(parts[0])
	if first <= 0 {
		return nil
	}
	if len(parts) == 1 {
		return []int{first}
	}
	last := parse(parts[1])
	if last < first || last-first > 9999 {
		return []int{first}
	}
	out := make([]int, 0, last-first+1)
	for episode := first; episode <= last; episode++ {
		out = append(out, episode)
	}
	return out
}

func (row transferHistoryMPRow) item() transferHistoryItem {
	kind := "movie"
	if row.Type.String == "电视剧" {
		kind = "tv"
	}
	season := 0
	if strings.HasPrefix(row.Seasons.String, "S") {
		season, _ = strconv.Atoi(strings.TrimPrefix(row.Seasons.String, "S"))
	}
	episodes := transferHistoryMPEpisodeRange(row.Episodes.String)
	status, fileStatus := "failed", "error"
	if row.Status == 1 {
		status, fileStatus = "success", "imported"
	}
	created := row.Date
	media := catalog.Media{ID: row.TMDBID.Int64, MediaType: kind, Title: row.Title.String, Year: func() int { year, _ := strconv.Atoi(row.Year.String); return year }(), ProviderSource: row.MediaSource.String, ProviderID: row.MediaID.String}
	item := transferHistoryItem{
		ID: strconv.FormatInt(row.ID, 10), FileID: row.FileID, ResourceSource: row.Src,
		PlanID: row.PlanID, JobID: row.JobID, JobState: map[bool]string{true: "succeeded", false: "failed"}[row.Status == 1], Media: media, Category: row.Category.String,
		EpisodeGroup: row.EpisodeGroup.String, Season: season, Episodes: episodes,
		Source: row.Src, Target: row.Dest.String, Mode: row.Mode.String, Size: row.Size,
		Status: status, FileStatus: fileStatus, Error: row.Errmsg.String,
		CreatedAt: created, UpdatedAt: created, CanRetry: row.Status == 0,
		CanRecognize: row.Src != "",
	}
	item.mpRecord = true
	return item
}

func (value *transferHistoryMPRow) scanFields() []any {
	return []any{&value.ID, &value.Src, &value.PlanID, &value.FileID, &value.AssetID, &value.JobID, &value.Size, &value.Dest,
		&value.Mode, &value.Type, &value.Category, &value.Title, &value.Year, &value.TMDBID,
		&value.MediaSource, &value.MediaID, &value.Seasons, &value.Episodes, &value.Status,
		&value.Errmsg, &value.Date, &value.EpisodeGroup}
}

func (a *App) scanTransferHistoryMP(row interface{ Scan(...any) error }) (transferHistoryItem, error) {
	var value transferHistoryMPRow
	if err := row.Scan(value.scanFields()...); err != nil {
		return transferHistoryItem{}, err
	}
	return value.item(), nil
}

// Read the count and page from the same SQLite snapshot.
type historyCountDisplay struct {
	version int64
	total   int
}

func (a *App) transferHistoryMPPage(ctx context.Context, page, size int) ([]transferHistoryItem, int, error) {
	if page < 1 {
		page = 1
	}
	if size < 1 || size > 1000 {
		size = 50
	}
	tx, err := a.Store.reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	var version int64
	common := page == 1 && size == 50
	if err = tx.QueryRowContext(ctx, "SELECT version FROM navigation_list_versions WHERE name='history'").Scan(&version); err != nil {
		return nil, 0, err
	}
	if common {
		if cached := a.historyPageCache.Load(); cached != nil && cached.version == version {
			return append([]transferHistoryItem{}, cached.rows...), cached.total, nil
		}
	}
	var total int
	if cached := a.historyCountCache.Load(); cached != nil && cached.version == version {
		total = cached.total
	} else {
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM transferhistory`).Scan(&total); err != nil {
			return nil, 0, err
		}
		a.historyCountCache.Store(&historyCountDisplay{version: version, total: total})
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+transferHistoryMPColumns+` FROM transferhistory ORDER BY date DESC,id DESC LIMIT ? OFFSET ?`, size, (page-1)*size)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	items := []transferHistoryItem{}
	for rows.Next() {
		item, err := a.scanTransferHistoryMP(rows)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		return nil, 0, err
	}
	if common {
		// Count variable-size database fields before retaining the common page.
		var size int
		for _, v := range items {
			size += len(v.Source) + len(v.Target) + len(v.ResourceSource) + len(v.Media.Title) + len(v.Media.ProviderID) + len(v.Media.ProviderSource) + len(v.Error) + len(v.Mode) + len(v.Category) + len(v.EpisodeGroup) + len(v.CreatedAt)*2 + len(v.PlanID) + len(v.FileID) + len(v.JobID) + len(v.Episodes)*8 + 1024
		}
		if size <= 512<<10 {
			a.historyPageCache.Store(&historyPageDisplay{version: version, total: total, rows: append([]transferHistoryItem{}, items...)})
		}
	}
	return items, total, nil
}

func (a *App) transferHistoryMPFiltered(ctx context.Context, page, size int, status, query, pattern string) ([]transferHistoryItem, int, error) {
	if status == "" && query == "" {
		return a.transferHistoryMPPage(ctx, page, size)
	}
	predicates := []string{}
	args := []any{}
	if status == "success" {
		predicates = append(predicates, "status=1")
	} else if status == "failed" {
		predicates = append(predicates, "status=0")
	}
	if query != "" {
		// MoviePilot semantics: jieba-tokenized LIKE over title, source and
		// destination. transferhistory rows are small again; no shadow search
		// table or trigram index is needed.
		predicates = append(predicates, `(lower(COALESCE(title,'')) LIKE lower(?) ESCAPE '\' OR lower(COALESCE(src,'')) LIKE lower(?) ESCAPE '\' OR lower(COALESCE(dest,'')) LIKE lower(?) ESCAPE '\')`)
		args = append(args, pattern, pattern, pattern)
	}
	where := ""
	if len(predicates) > 0 {
		where = " WHERE " + strings.Join(predicates, " AND ")
	}
	if query != "" {
		// One snapshot/query for page and total.
		rows, err := a.Store.reader().QueryContext(ctx, `SELECT `+transferHistoryMPColumns+`,COUNT(*) OVER() AS total FROM transferhistory`+where+` ORDER BY date DESC,id DESC LIMIT ? OFFSET ?`, append(append([]any{}, args...), size, (page-1)*size)...)
		if err != nil {
			return nil, 0, err
		}
		items := []transferHistoryItem{}
		total := 0
		for rows.Next() {
			var row transferHistoryMPRow
			if err = rows.Scan(append(row.scanFields(), &total)...); err != nil {
				_ = rows.Close()
				return nil, 0, err
			}
			items = append(items, row.item())
		}
		if err = rows.Err(); err != nil {
			_ = rows.Close()
			return nil, 0, err
		}
		_ = rows.Close()
		if len(items) > 0 {
			return items, total, nil
		}
		if err = a.Store.reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM transferhistory`+where, args...).Scan(&total); err != nil {
			return nil, 0, err
		}
		return items, total, nil
	}
	var total int
	if err := a.Store.reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM transferhistory`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	if total == 0 {
		return []transferHistoryItem{}, 0, nil
	}
	rows, err := a.Store.reader().QueryContext(ctx, `SELECT `+transferHistoryMPColumns+` FROM transferhistory`+where+` ORDER BY date DESC,id DESC LIMIT ? OFFSET ?`, append(args, size, (page-1)*size)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	items := []transferHistoryItem{}
	for rows.Next() {
		item, err := a.scanTransferHistoryMP(rows)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, item)
	}
	return items, total, rows.Err()
}

func (a *App) transferHistoryMPByID(ctx context.Context, id string) (transferHistoryItem, bool, error) {
	number, err := strconv.ParseInt(id, 10, 64)
	if err != nil || number <= 0 {
		return transferHistoryItem{}, false, nil
	}
	item, err := a.scanTransferHistoryMP(a.Store.reader().QueryRowContext(ctx, `SELECT `+transferHistoryMPColumns+` FROM transferhistory WHERE id=?`, number))
	if errors.Is(err, sql.ErrNoRows) {
		return transferHistoryItem{}, false, nil
	}
	if err != nil {
		return transferHistoryItem{}, false, err
	}
	return item, true, nil
}
