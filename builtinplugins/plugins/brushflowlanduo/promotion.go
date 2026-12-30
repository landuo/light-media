package brushflowlanduo

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	pyre "light-media/builtinplugins/plugins/brushflowlanduo/compat/pythonre"
)

const (
	promotionProbe = 900.0
	// Keep the safety stop longer than the 15 minute check/probe cadence so a
	// delayed check can never leave a paid download running past the deadline.
	promotionStopMargin   = 20 * time.Minute
	promotionClockVersion = 2
	promotionMaxRetry     = 900
	promotionPauseVerify  = "verify"
	promotionPauseNotFree = "notfree"
	// A task with no incomplete record to watch still re-reads its records
	// conservatively every probe interval. Task edits, clears and brush runs
	// invalidate that idle cache as well.
	promotionIdleInterval = 15 * time.Minute
)

func (p *Core) invalidateLegacyPromotionClocks(ctx context.Context, tasks []Task) error {
	for _, task := range tasks {
		if !task.B("del_no_free") {
			continue
		}
		stored, err := p.get(ctx, task.ID(), "torrents")
		if err != nil {
			return err
		}
		// The standard worker retains object bytes to preserve record order.
		// Decode those bytes before applying truth checks to individual rows.
		if _, object := stored.(json.RawMessage); !object && !truth(stored) {
			continue
		}
		records, err := decodeRecordSet(stored, true)
		if err != nil {
			return err
		}
		changed := false
		for _, hash := range records.Order {
			record := records.Values[hash]
			if record == nil || truth(record["deleted"]) || truth(record["promotion_clock_invalidated"]) || currentPromotionClock(record["promotion_clock_version"]) {
				continue
			}
			for _, key := range []string{"freedate", "freedate_diff", "promotion_verified_at", "promotion_probe_at"} {
				delete(record, key)
			}
			record["promotion_clock_invalidated"] = true
			changed = true
		}
		if changed {
			if err := p.put(ctx, task.ID(), "torrents", records); err != nil {
				return err
			}
		}
	}
	return nil
}

func currentPromotionClock(value any) bool {
	switch value.(type) {
	case json.Number, int, int64, float64:
		return number(value) == promotionClockVersion
	default:
		return false
	}
}

func match(name, s string) *pyre.CapturedMatch {
	m, e := sourcePatterns[name].SearchGroups(s, 0)
	if e != nil {
		return nil
	}
	return m
}
func group(m *pyre.CapturedMatch, i int) string {
	if m == nil || i >= len(m.Groups) || m.Groups[i] == nil {
		return ""
	}
	return *m.Groups[i]
}
func decimal(s string) int {
	n := 0
	for _, c := range s {
		v, ok := pyre.DecimalValue(c)
		if !ok {
			return 0
		}
		n = n*10 + v
	}
	return n
}
func pageMatches(name string, s pyre.Subject) bool {
	ok, _ := s.Matches(sourcePatterns[name])
	return ok
}
func eachMatch(name, s string, fn func(*pyre.CapturedMatch) bool) {
	subject, err := pyre.DecodeSubject(s)
	if err == nil {
		eachPageMatch(name, subject, fn)
	}
}
func eachPageMatch(name string, s pyre.Subject, fn func(*pyre.CapturedMatch) bool) {
	p := sourcePatterns[name]
	for from := 0; ; {
		m, e := s.SearchGroups(p, from)
		if e != nil || m == nil {
			return
		}
		if !fn(m) {
			return
		}
		if m.End <= from {
			return
		}
		from = m.End
	}
}
func parseZone(s string) *int {
	if s == "" {
		return nil
	}
	s = strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(s), " ", ""))
	if s == "Z" || s == "UTC" || s == "GMT" {
		n := 0
		return &n
	}
	sign := 1
	if strings.HasPrefix(s, "-") {
		sign = -1
	}
	s = strings.ReplaceAll(strings.TrimLeft(s, "+-"), ":", "")
	rs := []rune(s)
	if len(rs) != 4 {
		return nil
	}
	for _, c := range rs {
		if _, ok := pyre.DecimalValue(c); !ok {
			return nil
		}
	}
	h, m := decimal(string(rs[:2])), decimal(string(rs[2:]))
	if h > 14 || m > 59 {
		return nil
	}
	n := sign * (h*3600 + m*60)
	return &n
}
func parseDeadline(v any) (time.Time, *int, bool) {
	if v == nil {
		return time.Time{}, nil, false
	}
	s := strings.TrimSpace(text(v))
	if s == "" || len([]rune(s)) > 256 {
		return time.Time{}, nil, false
	}
	m := match("PROMOTION_DATE_PATTERN", s)
	if m == nil {
		return time.Time{}, nil, false
	}
	y, mo, d := decimal(group(m, 1)), decimal(group(m, 2)), decimal(group(m, 3))
	h, mi, se := decimal(group(m, 4)), decimal(group(m, 5)), decimal(group(m, 6))
	if y < 1 || y > 9999 || mo < 1 || mo > 12 || d < 1 || h > 23 || mi > 59 || se > 59 {
		return time.Time{}, nil, false
	}
	t := time.Date(y, time.Month(mo), d, h, mi, se, 0, time.UTC)
	if t.Year() != y || int(t.Month()) != mo || t.Day() != d {
		return time.Time{}, nil, false
	}
	if m.Groups[4] == nil {
		t = t.Add(24*time.Hour - time.Second)
	}
	return t, parseZone(group(m, 7)), true
}
func promotionDuration(v any) *int {
	if v == nil {
		return nil
	}
	s := strings.TrimSpace(text(v))
	if s == "" || len([]rune(s)) > 128 {
		return nil
	}
	total, matched := 0, false
	eachMatch("PROMOTION_DURATION_PATTERN", s, func(m *pyre.CapturedMatch) bool {
		unit := strings.ToLower(group(m, 2))
		factor := 60
		switch unit {
		case "天", "日", "day", "days":
			factor = 86400
		case "小时", "时", "hour", "hours", "hr", "hrs":
			factor = 3600
		}
		total += decimal(group(m, 1)) * factor
		matched = true
		return true
	})
	m := match("PROMOTION_LABELFREE_PATTERN", s)
	if m != nil {
		h, mi, se := decimal(group(m, 1)), decimal(group(m, 2)), decimal(group(m, 3))
		if mi < 60 && se < 60 {
			total += h*3600 + mi*60 + se
			matched = true
		}
	}
	if matched {
		return &total
	}
	return nil
}
func (p *Core) expiryAt(v any, offset float64) *time.Time {
	wall, zone, ok := parseDeadline(v)
	loc := p.h.Now().Location()
	if !ok {
		if seconds := promotionDuration(v); seconds != nil {
			t := p.h.Now().Add(time.Duration(*seconds) * time.Second)
			return &t
		}
		if truth(v) {
			p.h.Log(context.Background(), "warning", fmt.Sprintf("解析促销截止时间失败，将无法按截止时间删种：%q", v))
		}
		return nil
	}
	if zone != nil {
		t := time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), wall.Second(), 0, time.FixedZone("source", *zone)).In(loc)
		return &t
	}
	wall = wall.Add(time.Duration(offset * float64(time.Hour)))
	t := time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), wall.Second(), 0, loc)
	return &t
}
func (p *Core) expiryFromDiff(v, added any) *time.Time {
	seconds := promotionDuration(v)
	n := number(parseNumber(fallback(added, 0)))
	if seconds == nil || n <= 0 {
		return nil
	}
	t := time.Unix(0, int64(n*1e9)).In(p.h.Now().Location()).Add(time.Duration(*seconds) * time.Second)
	return &t
}
func (p *Core) resolveExpiry(t Task, r Row) (*time.Time, string) {
	if _, _, ok := parseDeadline(r["freedate"]); ok {
		if x := p.expiryAt(r["freedate"], t.N("timezone_offset")); x != nil {
			return x, ""
		}
	}
	if x := p.expiryFromDiff(r["freedate"], r["add_on"]); x != nil {
		return x, "剩余时间"
	}
	if x := p.expiryFromDiff(r["freedate_diff"], r["add_on"]); x != nil {
		return x, "剩余时间"
	}
	return nil, ""
}
func addedFree(r Row) bool {
	if v, ok := r["downloadvolumefactor"]; ok && v != nil {
		n := parseNumber(v)
		if n != nil {
			return number(n) == 0
		}
	}
	s := text(fallback(r["volume_factor"], ""))
	return s == "免费" || s == "2X免费" || s == "4X免费"
}
func iso(t time.Time) string {
	return t.Truncate(time.Microsecond).Format("2006-01-02T15:04:05.999999-07:00")
}
func (p *Core) promotionExpiry(ctx context.Context, t Task, r Row, verify bool) (*time.Time, string, error) {
	if page, err := url.Parse(text(r["page_url"])); err == nil && scopedNexusDetail(page) && verify {
		if p.nexusProbeDue(t, r) {
			ok, err := p.refreshPromotion(ctx, t, r, t.N("timezone_offset"))
			if err != nil || !ok {
				return nil, "", err
			}
		}
		// A failed new probe supersedes the old evidence. In particular an
		// earlier personal expiry cannot establish the end of a new global FREE.
		probe := number(parseNumber(fallback(r["promotion_nexus_probe_at"], 0)))
		if ended := number(parseNumber(fallback(r["promotion_ended_at"], 0))); ended > 0 && ended >= probe {
			return nil, "probe_ended", nil
		}
		if verified := number(parseNumber(fallback(r["promotion_verified_at"], 0))); verified <= 0 || verified < probe {
			return nil, "", nil
		}
		if truth(r["promotion_free_without_deadline"]) {
			return nil, "verified_free_without_deadline", nil
		}
		expiry, source := p.resolveExpiry(t, r)
		return expiry, source, nil
	}
	if truth(r["promotion_ended_at"]) {
		return nil, "probe_ended", nil
	}
	expiry, source := p.resolveExpiry(t, r)
	now := float64(p.h.Now().UnixNano()) / 1e9
	due := !truth(r["promotion_probe_at"]) || parseNumber(r["promotion_probe_at"]) == nil || now-number(r["promotion_probe_at"]) >= promotionProbe
	if !verify || expiry != nil && !due {
		return expiry, source, nil
	}
	ok, e := p.refreshPromotion(ctx, t, r, t.N("timezone_offset"))
	if e != nil {
		return nil, "", e
	}
	if ok {
		if truth(r["promotion_ended_at"]) {
			return nil, "probe_ended", nil
		}
		expiry, source = p.resolveExpiry(t, r)
		return expiry, source, nil
	}
	if expiry != nil {
		return expiry, source, nil
	}
	return nil, "", nil
}
func (p *Core) pageDeadline(s pyre.Subject, offset float64) *time.Time {
	for _, name := range []string{"PROMOTION_PAGE_REMAINING_PATTERN", "PROMOTION_PAGE_REMAINING_FALLBACK_PATTERN"} {
		var found *time.Time
		eachPageMatch(name, s, func(m *pyre.CapturedMatch) bool {
			v := group(m, 1)
			if _, _, ok := parseDeadline(v); ok {
				found = p.expiryAt(v, offset)
				return false
			}
			return true
		})
		if found != nil {
			return found
		}
	}
	return nil
}
func (p *Core) refreshPromotion(ctx context.Context, t Task, r Row, offset float64) (bool, error) {
	now := float64(p.h.Now().UnixNano()) / 1e9
	recordPage, _ := url.Parse(text(r["page_url"]))
	scoped := scopedNexusDetail(recordPage)
	if truth(r["promotion_ended_at"]) && !scoped {
		return true, nil
	}
	if !addedFree(r) {
		return false, nil
	}
	if scoped {
		if !p.nexusProbeDue(t, r) {
			return false, nil
		}
		r["promotion_nexus_probe_at"] = now
	} else if now-number(parseNumber(fallback(r["promotion_probe_at"], 0))) < promotionProbe {
		return false, nil
	}
	r["promotion_probe_at"] = now
	s, e := p.site(ctx, t)
	if e != nil {
		return false, e
	}
	if s == nil || !truth(r["page_url"]) {
		return false, nil
	}
	base := fallback(s.URL, s.Domain)
	u, e := url.Parse(text(base))
	if e != nil {
		return false, nil
	}
	page, e := url.Parse(text(r["page_url"]))
	if e != nil {
		return false, nil
	}
	page = u.ResolveReference(page)
	host := page.Hostname()
	mteam := mustPattern(`^/detail/(\d+)$`)
	mm, _ := mteam.SearchGroups(page.Path, 0)
	if mm != nil {
		hpat := mustPattern(`^(?:kp|api2?)\.m-team\.(?:cc|io)$`)
		if ok, _ := hpat.Search(host); ok {
			return p.refreshMTeam(ctx, t, r, s, group(mm, 1), host, offset, now)
		}
	}
	response, e := p.h.SiteRequest(ctx, s.ID, "GET", page.String(), nil)
	if e != nil {
		p.h.Log(ctx, "error", "读取种子促销信息失败："+e.Error())
		return false, nil
	}
	body := text(response["text"])
	if !truth(response["ok"]) || body == "" {
		return false, nil
	}
	if scopedNexusDetail(page) {
		until, ended, known := p.nexusDetailPromotion(ctx, s.ID, page, body, offset)
		if !known {
			return false, nil
		}
		wasOpen := truth(r["promotion_free_without_deadline"])
		delete(r, "promotion_free_without_deadline")
		if ended {
			r["promotion_ended_at"] = now
			return true, nil
		}
		if until.IsZero() {
			delete(r, "freedate")
			delete(r, "freedate_diff")
			r["promotion_free_without_deadline"] = true
			if !wasOpen {
				p.h.Log(ctx, "info", "刷流任务已核实种子当前免费，站点未标明截止时间："+text(r["title"]))
			}
		} else {
			if text(r["freedate"]) != iso(until) {
				p.h.Log(ctx, "info", "刷流任务读取到促销截止时间："+text(r["title"])+" "+iso(until))
			}
			r["freedate"] = iso(until)
		}
		r["promotion_verified_at"] = now
		r["promotion_clock_version"] = promotionClockVersion
		delete(r, "promotion_clock_invalidated")
		delete(r, "promotion_ended_at")
		return true, nil
	}
	subject, _ := pyre.DecodeSubject(body)
	if m, _ := subject.SearchGroups(sourcePatterns["PROMOTION_PAGE_OTHER_VERSIONS_PATTERN"], 0); m != nil {
		subject = subject[:m.Start]
	}
	if !pageMatches("PROMOTION_PAGE_TORRENT_PATTERN", subject) {
		p.h.Log(ctx, "warning", fmt.Sprintf("刷流任务读取到的不是种子页面，无法确认促销状态：%s，请检查站点 Cookie 是否有效", text(r["title"])))
		return false, nil
	}
	deadline := p.pageDeadline(subject, offset)
	if deadline != nil {
		if deadline.After(p.h.Now()) {
			if !pageMatches("PROMOTION_PAGE_MARKER_PATTERN", subject) {
				p.h.Log(ctx, "warning", "刷流任务详情页虽有促销倒计时，但未确认当前种子为免费："+text(r["title"]))
				return false, nil
			}
			r["freedate"] = iso(*deadline)
			r["promotion_verified_at"] = now
			r["promotion_clock_version"] = promotionClockVersion
			delete(r, "promotion_clock_invalidated")
			delete(r, "promotion_ended_at")
			p.h.Log(ctx, "info", "刷流任务读取到促销截止时间："+text(r["title"])+" "+text(r["freedate"]))
		} else {
			r["promotion_ended_at"] = now
			p.h.Log(ctx, "info", "刷流任务探测到促销已结束："+text(r["title"]))
		}
		return true, nil
	}
	if pageMatches("PROMOTION_PAGE_NONE_PATTERN", subject) && !pageMatches("PROMOTION_PAGE_MARKER_PATTERN", subject) {
		r["promotion_ended_at"] = now
		p.h.Log(ctx, "info", "刷流任务探测到站点已无促销："+text(r["title"]))
		return true, nil
	}
	if pageMatches("PROMOTION_PAGE_MARKER_PATTERN", subject) || pageMatches("PROMOTION_PAGE_REMAINING_HINT_PATTERN", subject) {
		return false, nil
	}
	p.h.Log(ctx, "warning", "刷流任务未能确认促销状态："+text(r["title"])+"，页面既没有促销剩余时间，也没有站点明确的“无优惠”说明")
	return false, nil
}
func (p *Core) refreshMTeam(ctx context.Context, t Task, r Row, s *Site, id, pageHost string, offset, now float64) (bool, error) {
	if !truth(s.Raw["apikey"]) {
		p.h.Log(ctx, "warning", "M-Team 站点未配置 API Key，无法核实种子促销")
		return false, nil
	}
	configured, _ := url.Parse(s.URL)
	host := ""
	if configured != nil {
		host = configured.Hostname()
	}
	ok, _ := mustPattern(`^api2?\.m-team\.(?:cc|io)$`).Search(host)
	if !ok {
		parts := strings.Split(pageHost, ".")
		host = "api.m-team." + parts[len(parts)-1]
	}
	result, e := p.h.SiteRequest(ctx, s.ID, "POST", "https://"+host+"/api/torrent/detail", Row{"id": id})
	if e != nil {
		p.h.Log(ctx, "error", "读取 M-Team 种子促销信息失败："+e.Error())
		return false, nil
	}
	payload := row(result["json"])
	if text(payload["code"]) != "0" {
		return false, nil
	}
	data := row(payload["data"])
	if text(data["id"]) != id {
		return false, nil
	}
	status, ok := data["status"].(map[string]any)
	if !ok {
		if v, ok := data["status"].(Row); ok {
			status = v
		} else {
			return false, nil
		}
	}
	discount, raw := status["discount"], status["discountEndTime"]
	if v, ok := status["promotionRule"].(map[string]any); ok {
		discount, raw = v["discount"], v["endTime"]
	} else if v, ok := status["promotionRule"].(Row); ok {
		discount, raw = v["discount"], v["endTime"]
	}
	mall := row(status["mallSingleFree"])
	if mall["status"] == "ONGOING" {
		discount, raw = "FREE", mall["endDate"]
	}
	if discount == nil {
		return false, nil
	}
	d := strings.ReplaceAll(strings.ToUpper(text(discount)), "_", "")
	if d != "FREE" && d != "2XFREE" && d != "FREE2X" {
		r["promotion_ended_at"] = now
		return true, nil
	}
	if _, _, ok := parseDeadline(raw); !ok {
		return false, nil
	}
	deadline := p.expiryAt(raw, offset)
	if deadline == nil {
		return false, nil
	}
	if !deadline.After(p.h.Now()) {
		r["promotion_ended_at"] = now
		return true, nil
	}
	r["freedate"] = iso(*deadline)
	r["promotion_verified_at"] = now
	r["promotion_clock_version"] = promotionClockVersion
	delete(r, "promotion_clock_invalidated")
	delete(r, "promotion_ended_at")
	return true, nil
}
func (p *Core) verifyCandidate(ctx context.Context, t Task, r Row) (bool, error) {
	ok, e := p.refreshPromotion(ctx, t, r, t.N("timezone_offset"))
	if e != nil || !ok {
		return false, e
	}
	if truth(r["promotion_ended_at"]) || !truth(r["promotion_verified_at"]) {
		return false, nil
	}
	if p.promotionConfirmedFree(r) {
		return true, nil
	}
	expiry, _ := p.resolveExpiry(t, r)
	return expiry != nil && p.h.Now().Add(promotionStopMargin).Before(*expiry), nil
}
func complete(r Row) bool {
	if v, ok := r["progress"]; ok && v != nil {
		n := parseNumber(v)
		return n != nil && number(n) >= 1
	}
	size := number(fallback(r["total_size"], fallback(r["size"], 0)))
	downloaded := parseNumber(fallback(r["downloaded"], 0))
	return size > 0 && downloaded != nil && number(downloaded) >= size
}
func (p *Core) promotionExpired(ctx context.Context, t Task, info, r Row) (bool, string, error) {
	if !t.B("del_no_free") || complete(info) {
		return false, "", nil
	}
	expiry, source, e := p.promotionExpiry(ctx, t, r, true)
	if e != nil {
		return false, "", e
	}
	if source == "probe_ended" {
		return true, "站点已无促销且下载未完成", nil
	}
	if source == "verified_free_without_deadline" {
		return false, "", nil
	}
	if expiry != nil {
		if !p.h.Now().Add(promotionStopMargin).Before(*expiry) {
			reason := "促销即将结束或已过期"
			if source != "" {
				reason += "（" + source + "）"
			}
			return true, reason, nil
		}
		return false, "", nil
	}
	if t.N("promo_max_hours") != 0 {
		n := number(parseNumber(fallback(info["add_on"], r["add_on"])))
		if n > 0 && float64(p.h.Now().UnixNano())/1e9-n >= t.N("promo_max_hours")*3600 {
			return true, fmt.Sprintf("促销截止时间未知，超过兜底时长 %s 小时仍未完成下载", text(t.Row["promo_max_hours"])), nil
		}
	}
	p.warnPromotion(ctx, info, r)
	return false, "", nil
}
func (p *Core) warnPromotion(ctx context.Context, info, r Row) {
	key := text(fallback(info["hash"], fallback(r["hash"], r["title"])))
	now := float64(p.h.Now().UnixNano()) / 1e9
	p.mu.Lock()
	if now-p.warned[key] < 21600 {
		p.mu.Unlock()
		return
	}
	p.warned[key] = now
	p.mu.Unlock()
	p.h.Log(ctx, "warning", fmt.Sprintf("刷流任务删除促销过期种子：%s 的促销截止时间缺失或无法解析（freedate=%q，freedate_diff=%q），未完成下载将先暂停，请检查站点时区、Cookie 或站点促销选择器配置", text(r["title"]), r["freedate"], r["freedate_diff"]))
}
func incompleteRecord(r Row) bool {
	if r == nil || truth(r["deleted"]) {
		return false
	}
	if v, ok := r["progress"]; ok && v != nil {
		if n := parseNumber(v); n != nil {
			return number(n) < 1
		}
	}
	size := number(fallback(r["size"], fallback(r["total_size"], 0)))
	downloaded := parseNumber(fallback(r["downloaded"], 0))
	return size <= 0 || downloaded == nil || number(downloaded) < size
}

func promotionPauseReason(r Row) string {
	if addedFree(r) {
		return promotionPauseVerify
	}
	return promotionPauseNotFree
}

// promotionSafe answers only from the last verified promotion record. A
// missing, stale or failed verification never authorizes an unfinished
// download; promotionExpired refreshes the record first when a probe is due.
func (p *Core) promotionSafe(t Task, r Row) bool {
	if r == nil || truth(r["deleted"]) || truth(r["promotion_ended_at"]) || !truth(r["promotion_verified_at"]) {
		return false
	}
	verified := number(parseNumber(fallback(r["promotion_verified_at"], 0)))
	now := float64(p.h.Now().UnixNano()) / 1e9
	if verified <= 0 || now-verified > 2*promotionProbe {
		return false
	}
	if last := number(parseNumber(fallback(r["promotion_probe_at"], 0))); last > verified {
		return false
	}
	if p.promotionConfirmedFree(r) {
		return true
	}
	expiry, _ := p.resolveExpiry(t, r)
	return expiry != nil && p.h.Now().Add(promotionStopMargin).Before(*expiry)
}

// promotionConfirmedFree reports whether the last probe confirmed the torrent is
// free right now even though the site published no end time. MoviePilot keeps
// such downloads running: promotionExpired only fires when a parsed deadline
// passes (engine.go promotionExpired, expiry.IsZero -> false). Pausing instead
// stranded the download and, while the slot counter treated paused torrents as
// downloading, stalled every later brush round (NAS 2026-12-10).
func (p *Core) promotionConfirmedFree(r Row) bool {
	if r == nil || truth(r["deleted"]) || truth(r["promotion_ended_at"]) || !truth(r["promotion_free_without_deadline"]) {
		return false
	}
	verified := number(parseNumber(fallback(r["promotion_verified_at"], 0)))
	now := float64(p.h.Now().UnixNano()) / 1e9
	if verified <= 0 || now-verified > 2*promotionProbe {
		return false
	}
	if last := number(parseNumber(fallback(r["promotion_probe_at"], 0))); last > verified {
		return false
	}
	return true
}

// pauseUnverified is the fail-closed path used when the downloader state
// cannot be read. It needs no daemon listing: the stored hashes are enough to
// issue one pause call, which stops download volume without deleting data.
func (p *Core) pauseUnverified(ctx context.Context, t Task, rs *RecordSet, reason string) ([]string, error) {
	candidates := []string{}
	for _, h := range rs.Order {
		r := rs.Values[h]
		if !incompleteRecord(r) || truth(r["promotion_paused_at"]) || truth(r["ownership_unverified"]) {
			continue
		}
		candidates = append(candidates, h)
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	// Stored progress can lag behind the daemon. Ask the exact-hash completed
	// reader first so a seeding torrent is never paused just because the full
	// list is temporarily unavailable. If that read also fails, fail closed.
	completed := map[string]bool{}
	if states, e := p.h.Completed(ctx, t.S("downloader"), candidates); e == nil {
		for _, d := range states {
			completed[torrentHash(d)] = true
		}
	} else {
		p.h.Log(ctx, "warning", "无法读取已完成种子，促销兜底将暂停全部未完成记录："+e.Error())
	}
	hashes := []string{}
	for _, h := range candidates {
		if !completed[h] {
			hashes = append(hashes, h)
		}
	}
	if len(hashes) == 0 {
		return nil, nil
	}
	ok, e := p.h.Pause(ctx, t.S("downloader"), hashes)
	if e != nil {
		return nil, e
	}
	if !ok {
		return nil, configError("促销状态无法确认，暂停未完成的刷流种子失败")
	}
	now := float64(p.h.Now().UnixNano()) / 1e9
	for _, h := range hashes {
		r := rs.Values[h]
		pauseReason := reason
		if pauseReason == "" {
			pauseReason = promotionPauseReason(r)
		}
		r["promotion_paused_at"] = now
		r["promotion_pause_reason"] = pauseReason
	}
	return hashes, nil
}

// promotionDeadlineDueFrom reports an expiry that is already inside the safety
// margin. nextPromotionFrom folds the same expiry - margin into the cached
// clock; CheckPromotion keeps this explicit check after loading records as a
// safety net for records written under older clock versions.
func (p *Core) promotionDeadlineDueFrom(t Task, rs *RecordSet) bool {
	now := p.h.Now()
	for _, k := range rs.Order {
		r := rs.Values[k]
		if truth(r["deleted"]) || complete(r) || truth(r["ownership_unverified"]) {
			continue
		}
		// A confirmed undated free record is kept downloading regardless of any
		// legacy freedate still stored on it (promotionExpired returns early).
		if p.promotionConfirmedFree(r) {
			continue
		}
		expiry, _ := p.resolveExpiry(t, r)
		if expiry != nil && !now.Add(promotionStopMargin).Before(*expiry) {
			return true
		}
	}
	return false
}

func promotionRetryDelay(failures int) float64 {
	if failures <= 1 {
		return 60
	}
	delay := 60.0
	for i := 1; i < failures; i++ {
		delay *= 2
		if delay >= promotionMaxRetry {
			return promotionMaxRetry
		}
	}
	return delay
}

func (p *Core) markPromotionFailure(id string) {
	failures := int(number(p.Runtime(id)["promotion_failures"])) + 1
	// A failed check invalidates the cached next-check time. The retry gate
	// below owns the next attempt, and a successful retry recomputes the cache.
	p.SetRuntime(id, Row{"promotion_failures": failures,
		"promotion_retry_at": float64(p.h.Now().Unix()) + promotionRetryDelay(failures),
		"promotion_next_at":  nil})
}

func (p *Core) clearPromotionFailure(id string) {
	if number(p.Runtime(id)["promotion_failures"]) == 0 && p.Runtime(id)["promotion_retry_at"] == nil {
		return
	}
	p.SetRuntime(id, Row{"promotion_failures": 0, "promotion_retry_at": nil})
}

// setPromotionNext stores the promotion clock as Unix seconds without dropping
// the fractional part, so a deadline-margin boundary is not rounded early.
func (p *Core) setPromotionNext(id string, next time.Time) {
	p.SetRuntime(id, Row{"promotion_next_at": float64(next.UnixNano()) / 1e9})
}

// invalidatePromotionNext drops only the cached next-check time. Failure
// backoff, run state and all other runtime fields are preserved.
func (p *Core) invalidatePromotionNext(id string) {
	p.SetRuntime(id, Row{"promotion_next_at": nil})
}

// invalidateAllPromotionNext drops cached clocks for every configured task.
// Used when plugin enablement or a global deletion can change what the clocks
// would have computed.
func (p *Core) invalidateAllPromotionNext() {
	for _, t := range p.Config().Tasks {
		p.invalidatePromotionNext(t.ID())
	}
}

func promotionProbeAt(r Row) float64 {
	last := number(parseNumber(r["promotion_probe_at"]))
	// Scoped Nexus detail probes record both timestamps; either one may be the
	// newest evidence after a legacy data migration.
	if nexus := number(parseNumber(r["promotion_nexus_probe_at"])); nexus > last {
		last = nexus
	}
	return last
}

func (p *Core) nextPromotionFrom(ctx context.Context, t Task, rs *RecordSet) (*time.Time, error) {
	now := p.h.Now()
	var next *time.Time
	add := func(t time.Time) {
		if next == nil || t.Before(*next) {
			v := t
			next = &v
		}
	}
	for _, k := range rs.Order {
		r := rs.Values[k]
		if truth(r["deleted"]) || complete(r) || truth(r["ownership_unverified"]) {
			continue
		}
		// A paused record is re-verified on the normal probe cadence. Without
		// this entry a failed verification would stay paused forever. A newer
		// probe restarts that cadence, so a re-verified record is not rechecked
		// against its original pause time on every tick.
		if truth(r["promotion_paused_at"]) {
			base := number(parseNumber(fallback(r["promotion_paused_at"], 0)))
			if probe := promotionProbeAt(r); probe > base {
				base = probe
			}
			if base > 0 {
				add(time.Unix(0, int64((base+promotionProbe)*1e9)).In(now.Location()))
			} else {
				add(now)
			}
			// A paused record still expires: the check phase deletes an incomplete
			// torrent inside the safety margin even while paused. "Never free"
			// pauses are intentionally never re-probed or resumed, but a stray
			// deadline still keeps the margin entry so the cache invariant holds.
			if expiry, _ := p.resolveExpiry(t, r); expiry != nil {
				add(expiry.Add(-promotionStopMargin))
			}
			continue
		}
		if !truth(r["promotion_verified_at"]) {
			add(now)
			continue
		}
		expiry, source, e := p.promotionExpiry(ctx, t, r, false)
		if e != nil {
			return nil, e
		}
		if source == "probe_ended" {
			add(now)
			continue
		}
		// A freshly confirmed undated free record is safe (promotionExpired
		// keeps it downloading), so it is only revisited on its probe cadence.
		// Any other verified record without a resolvable deadline is unsafe and
		// must be checked immediately so the check phase can pause it.
		confirmedFree := p.promotionConfirmedFree(r)
		if expiry != nil {
			if !confirmedFree {
				add(expiry.Add(-promotionStopMargin))
			}
		} else if !confirmedFree {
			add(now)
		}
		last := promotionProbeAt(r)
		if last > 0 {
			add(time.Unix(0, int64((last+promotionProbe)*1e9)).In(now.Location()))
		} else {
			add(now)
		}
	}
	if next == nil {
		// Nothing incomplete to watch: conservatively wait one probe interval
		// before reading records again. Record mutations outside this clock
		// invalidate the cache explicitly.
		p.setPromotionNext(t.ID(), now.Add(promotionIdleInterval))
		return nil, nil
	}
	p.setPromotionNext(t.ID(), *next)
	return next, nil
}

// promotionNextMargin reports the earliest future expiry minus the safety
// margin among records that the promotion check could still delete. It lets
// refreshPromotionNext keep a future stop-margin entry when the raw minimum is
// already in the past because of a stale re-verification time.
func (p *Core) promotionNextMargin(t Task, rs *RecordSet) *time.Time {
	now := p.h.Now()
	var next *time.Time
	for _, k := range rs.Order {
		r := rs.Values[k]
		if truth(r["deleted"]) || complete(r) || p.promotionConfirmedFree(r) {
			continue
		}
		expiry, _ := p.resolveExpiry(t, r)
		if expiry == nil {
			continue
		}
		at := expiry.Add(-promotionStopMargin)
		if at.After(now) && (next == nil || at.Before(*next)) {
			v := at
			next = &v
		}
	}
	return next
}

// refreshPromotionNext recomputes the clock from the records a successful
// runCheck just persisted. A recomputed instant that is already due means the
// check has just handled every due record (for example an intentionally paused
// "never free" torrent that is not resumed automatically); wait one probe
// interval instead of re-running a full check on every one-minute tick, unless
// a future stop-margin entry is sooner than that.
func (p *Core) refreshPromotionNext(ctx context.Context, t Task, rs *RecordSet) {
	if !t.B("del_no_free") {
		return
	}
	next, e := p.nextPromotionFrom(ctx, t, rs)
	if e != nil {
		p.h.Log(ctx, "warning", "计算下次促销检查时间失败："+e.Error())
		p.invalidatePromotionNext(t.ID())
		return
	}
	if next == nil {
		return
	}
	now := p.h.Now()
	if next.After(now) {
		return
	}
	// Keep a genuine stop-margin entry due so the next tick checks it again
	// (the check phase may intentionally leave a record paused). Other past
	// entries are leftovers the check has just handled.
	if p.promotionDeadlineDueFrom(t, rs) {
		return
	}
	wait := now.Add(promotionIdleInterval)
	if margin := p.promotionNextMargin(t, rs); margin != nil && margin.Before(wait) {
		wait = *margin
	}
	p.setPromotionNext(t.ID(), wait)
}

func (p *Core) CheckPromotion(ctx context.Context, id string) error {
	t, ok := p.task(id)
	if !ok || !p.Enabled() || !t.B("enabled") || !t.B("del_no_free") {
		return nil
	}
	rt := p.Runtime(id)
	now := p.h.Now()
	nowAt := float64(now.UnixNano()) / 1e9
	// Failed checks back off so a broken daemon or site cannot turn the
	// one-minute promotion clock into a request storm. The first failure has
	// already paused every unfinished managed torrent.
	retryAt := number(rt["promotion_retry_at"])
	if retryAt > nowAt {
		return nil
	}
	if retryAt > 0 {
		// A previous failure is due for retry. Run the check even though the
		// records may look calm now; a successful run recomputes the clock and
		// a failed run schedules the next exponential backoff retry.
		return p.Check(ctx, id, false)
	}
	// The cached clock is the minimum of every incomplete record's expiry
	// inside the stop margin, its next probe, and any paused re-verification
	// time. While now is before it, no record can be inside promotionStopMargin,
	// so skip the host read entirely.
	if cached, ok := rt["promotion_next_at"]; ok && cached != nil {
		if nextAt := number(cached); nextAt > 0 && nowAt < nextAt {
			return nil
		}
	}
	rs, e := p.records(ctx, t.ID(), "torrents")
	if e != nil {
		return e
	}
	// Keep the explicit margin check as a safety net for records produced by
	// older data: nextPromotionFrom folds expiry-margin in, but a stop-margin
	// expiry must never wait for the ordinary probe cadence.
	deadline := p.promotionDeadlineDueFrom(t, rs)
	next, e := p.nextPromotionFrom(ctx, t, rs)
	if e != nil {
		return e
	}
	// nextPromotionFrom already stored the raw next-check time (or the idle
	// interval when nothing incomplete is left to watch).
	if next == nil {
		return nil
	}
	if !deadline && next.After(p.h.Now()) {
		return nil
	}
	return p.Check(ctx, id, false)
}
