package app

import (
	"sort"
	"strings"

	"light-media/internal/download"
)

// downloadTaskIndex finds tasks for an intent's hash without rebuilding the
// 40/64-character prefix rules in sameHash on every pair.
type downloadTaskIndex struct {
	tasks    []download.Task
	full     map[string][]int
	prefix40 map[string][]int
}

func newDownloadTaskIndex(tasks []download.Task) downloadTaskIndex {
	index := downloadTaskIndex{
		tasks:    tasks,
		full:     make(map[string][]int),
		prefix40: make(map[string][]int),
	}
	for i, task := range tasks {
		hash := strings.ToLower(task.Hash)
		index.full[hash] = append(index.full[hash], i)
		if len(hash) == 64 {
			index.prefix40[hash[:40]] = append(index.prefix40[hash[:40]], i)
		}
	}
	return index
}

// matches mirrors sameHash, including the old 40-character/64-character
// prefix rule, and keeps the task-list order used by the previous nested loop.
func (index downloadTaskIndex) matches(hash string) []download.Task {
	hash = strings.ToLower(hash)
	var keys [][]int
	switch len(hash) {
	case 64:
		keys = [][]int{index.full[hash], index.full[hash[:40]]}
	case 40:
		keys = [][]int{index.full[hash], index.prefix40[hash]}
	default:
		keys = [][]int{index.full[hash]}
	}
	var ids []int
	for _, list := range keys {
		ids = append(ids, list...)
	}
	if len(ids) > 1 {
		sort.Ints(ids)
	}
	out := make([]download.Task, 0, len(ids))
	for _, id := range ids {
		out = append(out, index.tasks[id])
	}
	return out
}
