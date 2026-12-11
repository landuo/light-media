package app

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// An explicit "check now" click must not be rejected while an automatic check
// for the same subscription is still running. Exactly one follow-up is kept;
// repeated clicks reuse it.
func TestEnqueueSubscriptionCheckBehindRunningJob(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	running := Job{ID: "job_running_check", Kind: "subscription", State: "running", Payload: json.RawMessage(`{"id":"sub_target","revision":3}`), RunAt: time.Now().Unix(), CreatedAt: now(), UpdatedAt: now()}
	a.indexEnqueue(running)
	s := Subscription{ID: "sub_target", Revision: 3}
	out, err := a.enqueueSubscriptionCheck(ctx, s)
	if err != nil {
		t.Fatal("check behind a running job must be accepted", err)
	}
	job, ok := out.(Job)
	if !ok || job.State != "queued" || job.Kind != "subscription" {
		t.Fatalf("expected a queued follow-up, got %#v", out)
	}
	if again, err := a.enqueueSubscriptionCheck(ctx, s); err != nil {
		t.Fatal("repeated click must reuse the queued follow-up", err)
	} else if reused, ok := again.(Job); !ok || reused.ID != job.ID {
		t.Fatalf("repeated click created another follow-up: %#v vs %s", again, job.ID)
	}
	// No subject job: the ordinary enqueue path still applies.
	a.indexRemove(running.ID)
	a.indexRemove(job.ID)
	fresh, err := a.enqueueSubscriptionCheck(ctx, s)
	if err != nil {
		t.Fatal("ordinary check enqueue failed", err)
	}
	if freshJob, ok := fresh.(Job); !ok || freshJob.State != "queued" {
		t.Fatalf("ordinary check did not queue: %#v", fresh)
	}
}
