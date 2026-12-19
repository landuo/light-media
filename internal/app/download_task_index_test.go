package app

import (
	"reflect"
	"strings"
	"testing"

	"light-media/internal/download"
)

func TestDownloadTaskIndexMatchesSameHash(t *testing.T) {
	forty := strings.Repeat("a", 40)
	tasks := []download.Task{
		{ID: "forty", Hash: strings.Repeat("a", 40)},
		{ID: "forty-upper", Hash: strings.Repeat("A", 40)},
		{ID: "sixty-four", Hash: strings.Repeat("a", 64)},
		{ID: "sixty-four-other", Hash: forty + strings.Repeat("d", 24)},
		{ID: "other", Hash: strings.Repeat("b", 40)},
	}
	index := newDownloadTaskIndex(tasks)
	for _, query := range []string{
		forty,
		strings.Repeat("A", 40),
		strings.Repeat("a", 64),
		strings.Repeat("A", 64),
		forty + strings.Repeat("d", 24),
		strings.Repeat("b", 40),
		strings.Repeat("c", 32),
		"",
	} {
		var want, got []string
		for _, task := range tasks {
			if sameHash(task.Hash, query) {
				want = append(want, task.ID)
			}
		}
		for _, task := range index.matches(query) {
			got = append(got, task.ID)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("query %q: got %v, want %v", query, got, want)
		}
	}
}
