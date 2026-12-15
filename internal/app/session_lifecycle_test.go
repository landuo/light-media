package app

import (
	"testing"
	"time"
)

func TestExpiredSessionsArePrunedOnLogin(t *testing.T) {
	a := newTestApp(t)
	setupTestAdmin(t, a)
	if _, err := a.Store.DB.Exec(`INSERT INTO sessions VALUES(?,?)`, "expired-token-hash", time.Now().Add(-time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	w := callTest(t, a.Handler(), "POST", "/api/auth/login", `{"username":"admin","password":"a-strong-test-password"}`, nil, "")
	if w.Code != 200 {
		t.Fatalf("login after expired session: %d %s", w.Code, w.Body)
	}
	var count int
	if err := a.Store.DB.QueryRow(`SELECT COUNT(*) FROM sessions WHERE token_hash='expired-token-hash'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("expired session remained after login")
	}
}
