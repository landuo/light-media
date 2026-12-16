package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"light-media/internal/catalog"
	"light-media/internal/sites"
)

func TestDecisionLogStoresOnlyJobDetailFields(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	out := SearchOutput{
		WorkflowID: "wf-compact-decision",
		Sites:      []SiteStatus{{ID: "site-a", Status: "ok", Count: 1}},
		Candidates: []Candidate{{
			Resource: sites.Resource{
				ID:         "resource-a",
				SiteID:     "site-a",
				Title:      "Compact Candidate",
				DetailsURL: "https://private.example/details",
			},
			Accepted:          true,
			NeedsConfirmation: false,
			Reasons:           []string{"符合筛选"},
		}},
	}
	a.saveDecision(ctx, out, catalog.Media{ID: 77, MediaType: "movie", Title: "Movie"})
	records, err := a.decisionRecords(ctx, out.WorkflowID)
	if err != nil || len(records) != 1 {
		t.Fatalf("decision records: %d %v", len(records), err)
	}
	var stored struct {
		Candidates []struct {
			Resource struct {
				Title  string `json:"title"`
				SiteID string `json:"site_id"`
			} `json:"resource"`
			Accepted bool     `json:"accepted"`
			Reasons  []string `json:"reasons"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(records[0], &stored); err != nil || len(stored.Candidates) != 1 {
		t.Fatalf("decision payload: %s %v", records[0], err)
	}
	if stored.Candidates[0].Resource.Title != "Compact Candidate" || stored.Candidates[0].Resource.SiteID != "site-a" || !stored.Candidates[0].Accepted || len(stored.Candidates[0].Reasons) != 1 {
		t.Fatalf("decision fields changed: %+v", stored.Candidates[0])
	}
	if strings.Contains(string(records[0]), "private.example") || strings.Contains(string(records[0]), "resource-a") {
		t.Fatalf("decision log retained full resource document: %s", records[0])
	}
}
