package sitestatistic

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// Source __get_data falls back up to seven days and __get_total_elements
// subtracts whatever previous row it selected. A collection gap must not hide
// the chart or replace it with an invented "adjacent day" requirement.
func TestTodayIncrementUsesSelectedPreviousAcrossGap(t *testing.T) {
	cur := Data{"domain": "x", "name": "X", "updated_day": "2026-11-13", "upload": float64(100 << 30)}
	gap := Data{"domain": "x", "name": "X", "updated_day": "2026-11-09", "upload": float64(50 << 30)}
	raw, err := json.Marshal(elements(Selected{Day: "2026-11-13", Current: []Data{cur}, Previous: []Data{gap}}, "today"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"series":[50]`)) {
		t.Fatalf("selected previous row missing from increment: %s", raw)
	}
	if bytes.Contains(raw, []byte("无法计算")) || bytes.Contains(raw, []byte("没有相邻")) {
		t.Fatalf("invented no-baseline message replaced source chart: %s", raw)
	}
	prev := Data{"domain": "x", "name": "X", "updated_day": "2026-11-12", "upload": float64(90 << 30)}
	raw, err = json.Marshal(elements(Selected{Day: "2026-11-13", Current: []Data{cur}, Previous: []Data{prev}}, "today"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"series":[10]`)) {
		t.Fatalf("adjacent day increment missing: %s", raw)
	}
}

func TestTodayChartsStayWhenNoPreviousRow(t *testing.T) {
	cur := Data{"domain": "x", "name": "X", "updated_day": "2026-11-13", "upload": float64(100 << 30)}
	raw, err := json.Marshal(elements(Selected{Day: "2026-11-13", Current: []Data{cur}}, "today"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(raw), `"component":"VApexChart"`); got != 2 {
		t.Fatalf("source still renders two chart nodes with no previous row: %s", raw)
	}
	if !bytes.Contains(raw, []byte(`"series":[]`)) || !bytes.Contains(raw, []byte(`"noData":{"text":"暂无数据"}`)) {
		t.Fatalf("empty charts lost source noData state: %s", raw)
	}
	if bytes.Contains(raw, []byte("无法计算")) {
		t.Fatalf("invented no-baseline alert present: %s", raw)
	}
}
