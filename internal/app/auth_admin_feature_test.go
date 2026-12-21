package app

import (
	"testing"
)

// A failed MoviePilot user projection must roll back the admin credential too;
// otherwise setup reports failure but leaves an admin that cannot be retried.
func TestAuthSetupRollsBackAdminWhenUserProjectionFails(t *testing.T) {
	a := newTestApp(t)
	if _, err := a.Store.DB.Exec(`CREATE TRIGGER fixture_reject_user BEFORE INSERT ON "user" BEGIN SELECT RAISE(ABORT, 'fixture user projection failure'); END`); err != nil {
		t.Fatal(err)
	}
	setup := `{"username":"admin","password":"a-strong-test-password"}`
	if w := callTest(t, a.Handler(), "POST", "/api/auth/setup", setup, nil, ""); w.Code != 500 {
		t.Fatalf("setup with failing projection = %d %s", w.Code, w.Body)
	}
	var admins int
	if err := a.Store.DB.QueryRow(`SELECT COUNT(*) FROM admin`).Scan(&admins); err != nil || admins != 0 {
		t.Fatalf("failed setup left %d admin rows, err=%v", admins, err)
	}
	if _, err := a.Store.DB.Exec(`DROP TRIGGER fixture_reject_user`); err != nil {
		t.Fatal(err)
	}
	if w := callTest(t, a.Handler(), "POST", "/api/auth/setup", setup, nil, ""); w.Code != 200 {
		t.Fatalf("retry setup after projection failure = %d %s", w.Code, w.Body)
	}
	var users int
	if err := a.Store.DB.QueryRow(`SELECT COUNT(*) FROM admin`).Scan(&admins); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.DB.QueryRow(`SELECT COUNT(*) FROM "user"`).Scan(&users); err != nil || admins != 1 || users != 1 {
		t.Fatalf("setup rows admin=%d user=%d, err=%v", admins, users, err)
	}
}
