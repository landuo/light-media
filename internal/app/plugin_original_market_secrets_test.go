package app

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// GitHub tokens are write-only settings: the market settings read reports
// only their presence, while blank writes preserve stored values and explicit
// clear flags/events remove them.
func TestPluginMarketSettingsReadKeepsGitHubTokensWriteOnly(t *testing.T) {
	a := newTestApp(t)
	const global = "OWNED_GLOBAL_GITHUB_TOKEN"
	const repo = "owner/repo:OWNED_REPO_GITHUB_TOKEN"
	put := func(body string) {
		t.Helper()
		req := httptest.NewRequest("PUT", "/api/plugins/markets", strings.NewReader(body))
		if _, err := a.pluginMarketsHTTP(httptest.NewRecorder(), req); err != nil {
			t.Fatalf("PUT /plugins/markets: %v", err)
		}
	}
	put(`{"github_proxy":"https://mirror.invalid/prefix","github_token":"` + global + `","repo_github_token":"` + repo + `"}`)
	if got := a.Settings(); got.GitHubToken != global || got.RepoGitHubToken != repo {
		t.Fatalf("stored tokens = %q %q, want saved values", got.GitHubToken, got.RepoGitHubToken)
	}
	out, err := a.pluginMarketsHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/plugins/markets", nil))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), global) || strings.Contains(string(raw), "OWNED_REPO_GITHUB_TOKEN") {
		t.Fatalf("market settings read exposed GitHub tokens: %s", raw)
	}
	for _, name := range []string{`"github_token_set":true`, `"repo_github_token_set":true`} {
		if !strings.Contains(string(raw), name) {
			t.Fatalf("market settings read omitted %s: %s", name, raw)
		}
	}
	public := a.publicSettings()
	publicRaw, err := json.Marshal(public)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(publicRaw), global) || strings.Contains(string(publicRaw), "OWNED_REPO_GITHUB_TOKEN") {
		t.Fatalf("public settings read exposed GitHub tokens: %s", publicRaw)
	}
	state, _ := public["secret_state"].(map[string]any)
	if state["github_token"] != true || state["repo_github_token"] != true {
		t.Fatalf("public settings secret state missing GitHub token flags: %#v", state)
	}
	// A blank token field keeps the stored credential (not overwritten blank).
	put(`{"github_token":"","repo_github_token":""}`)
	if got := a.Settings(); got.GitHubToken != global || got.RepoGitHubToken != repo {
		t.Fatalf("blank write discarded tokens: %q %q", got.GitHubToken, got.RepoGitHubToken)
	}
	put(`{"clear_github_token":true,"clear_repo_github_token":true}`)
	if got := a.Settings(); got.GitHubToken != "" || got.RepoGitHubToken != "" {
		t.Fatalf("explicit clear retained tokens: %q %q", got.GitHubToken, got.RepoGitHubToken)
	}
}
