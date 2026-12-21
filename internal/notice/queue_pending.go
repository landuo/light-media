package notice

// PendingCount reports how many calls are queued without deep-copying them.
// The plugin host uses it as an idle fast path instead of Pending, whose
// result is a cloned snapshot.
func (q *Queue) PendingCount() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.pending)
}
