package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestDescribeProposalShowsItsDetailsAndReviews(t *testing.T) {
	admin := map[string]string{"subject": "u_admin", "email": "admin@example.com"}
	owner := map[string]string{"subject": "u_owner", "email": "owner@example.com"}
	proposalCLITest(t, map[string]http.HandlerFunc{
		"GET /api/proposals/p_3f9a2b7c": respondJSON(testProposal("pending")),
		"GET /api/proposals/p_3f9a2b7c/history": respondJSON(map[string]any{"reviews": []any{
			map[string]any{"reviewer": admin, "update_number": 1, "verdict": "approved"},
			map[string]any{"reviewer": owner, "update_number": 2, "verdict": "approved"},
			map[string]any{"reviewer": admin, "update_number": 2, "verdict": "approved"},
			map[string]any{"reviewer": admin, "update_number": 2, "verdict": "blocked", "previous": "approved"},
			map[string]any{"reviewer": owner, "update_number": 2, "verdict": nil, "previous": "approved"},
		}}),
	})

	out := captureStdout(t, func() { cmdDescribe([]string{"p_3f9a2b7c"}) })
	want := `Title     Add a weekly digest
Status    Pending
Goal      reading-list (goal_c7d2f0a4e8)
Updated   2m ago

Reviews
  admin@example.com  blocked
`
	if out != want {
		t.Fatalf("describe output:\n%s\nwant:\n%s", out, want)
	}
}

func TestDescribeRestoreProposalNamesTheRevision(t *testing.T) {
	restore := testProposal("pending")
	restore["action"], restore["source_revision_id"] = "restore", "rev_8f21c47a91ee"
	proposalCLITest(t, map[string]http.HandlerFunc{
		"GET /api/proposals/p_3f9a2b7c":         respondJSON(restore),
		"GET /api/proposals/p_3f9a2b7c/history": respondJSON(map[string]any{"reviews": []any{}}),
	})
	out := captureStdout(t, func() { cmdDescribe([]string{"p_3f9a2b7c"}) })
	if want := "Goal      reading-list (goal_c7d2f0a4e8)\nRestores  rev_8f21c47a91ee\nUpdated   2m ago\n"; !strings.HasSuffix(out, want) {
		t.Fatalf("describe output:\n%s\nwant it to end with:\n%s", out, want)
	}
}
