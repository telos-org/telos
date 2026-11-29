package cloud

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGoalHistoryReadsOnePageInTheSelectedContext(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer history-token" || r.Header.Get("X-Telos-Org-Id") != "org_team" {
			t.Errorf("missing history request authentication or context")
		}
		if r.URL.Path != "/api/deployments/g_test/revisions/summary" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if r.URL.Query().Get("before") != "9" || r.URL.Query().Get("limit") != "3" {
			t.Errorf("query = %q", r.URL.RawQuery)
		}
		io.WriteString(w, `{"current_revision_id":"rev_12","revisions":[{"id":"rev_8","sequence":8,"package_ref":"@acme/notes:1.0.0"}],"next_before":8}`)
	}))
	defer server.Close()
	client := NewClient(server.URL, "history-token")
	client.OrgID = "org_team"
	page, err := client.GoalHistory(context.Background(), "g_test", 3, 9)
	if err != nil || len(page.Changes) != 1 || page.Changes[0].PackageRef != "@acme/notes:1.0.0" || *page.NextBefore != 8 {
		t.Fatalf("page = %+v, err = %v", page, err)
	}
}

func TestGoalHistoryRejectsMalformedPages(t *testing.T) {
	for name, body := range map[string]string{
		"no current change":   `{"current_revision_id":"","revisions":[]}`,
		"no changes field":    `{"current_revision_id":"rev_2"}`,
		"oldest first":        `{"current_revision_id":"rev_2","revisions":[{"id":"rev_1","sequence":1},{"id":"rev_2","sequence":2}]}`,
		"not before cursor":   `{"current_revision_id":"rev_9","revisions":[{"id":"rev_9","sequence":9}]}`,
		"cursor ahead":        `{"current_revision_id":"rev_2","revisions":[{"id":"rev_2","sequence":2}],"next_before":3}`,
		"cursor on no change": `{"current_revision_id":"rev_2","revisions":[],"next_before":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, body)
			}))
			defer server.Close()
			before := 0
			if name == "not before cursor" {
				before = 5
			}
			_, err := NewClient(server.URL, "token").GoalHistory(context.Background(), "g_test", 10, before)
			if err == nil || !strings.Contains(err.Error(), "Goal history") {
				t.Fatalf("error = %v", err)
			}
		})
	}
}
