package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"light-media/internal/sites"
)

// Downloading the credential-bearing site export is a sensitive read and must
// leave an audit record, while the audit row itself never stores credentials.
func TestSiteExportCredentialDownloadIsAuditedWithoutCredentials(t *testing.T) {
	a := newTestApp(t)
	cookie := setupTestAdmin(t, a)
	const secret = "fixture-export-secret-cookie"
	site := SiteConfig{Config: sites.Config{Kind: "nexusphp", Name: "导出站点", BaseURL: "https://export.example.com", Cookie: secret}, Enabled: true}
	if _, err := a.saveManagedSite(context.Background(), site); err != nil {
		t.Fatal(err)
	}
	w := callTest(t, a.Handler(), "GET", "/api/sites/export", "", cookie, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), secret) {
		t.Fatalf("explicit export did not include site credentials: %d %s", w.Code, w.Body)
	}
	audits, err := a.auditRecords(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, raw := range audits {
		var row map[string]any
		if json.Unmarshal(raw, &row) != nil {
			continue
		}
		if row["operation"] == "GET.sites.export" && row["http_status"] == float64(200) {
			found = true
		}
	}
	if !found {
		t.Fatalf("site export audit record missing: %+v", audits)
	}
	encoded, _ := json.Marshal(audits)
	if strings.Contains(string(encoded), secret) {
		t.Fatal("site export audit record leaked credentials")
	}
}
