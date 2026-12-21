package app

import (
	"context"
	"testing"
)

// A failed reservation query must be reported as an error, not as a successful
// repair that released zero slots.
func TestReleaseFinishedReservationsReportsQueryError(t *testing.T) {
	a := newTestApp(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if released, err := a.releaseFinishedReservations(ctx); err == nil || released != 0 {
		t.Fatalf("cancelled reservation query = %d, %v; want error", released, err)
	}
}
