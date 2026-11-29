package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// historyChange is a change record as Cloud's history summary returns it.
func historyChange(sequence int, version, author, message string) map[string]any {
	committed := time.Date(2026, 11, sequence, 9, 30, 0, 0, time.Local)
	return map[string]any{
		"id":           fmt.Sprintf("rev_%d", sequence),
		"sequence":     sequence,
		"kind":         "deploy",
		"package_ref":  "@acme/reading-list:" + version,
		"message":      message,
		"created_by":   map[string]any{"subject": "user_" + strings.ToLower(author), "name": author},
		"committed_at": committed.UTC().Format(time.RFC3339),
		"snapshot":     map[string]any{"status": "available", "captured_at": nil},
	}
}

func TestHistoryListsChangesNewestFirstAndMarksTheCurrentOne(t *testing.T) {
	proposalCLITest(t, map[string]http.HandlerFunc{
		"GET /api/deployments/g_c7d2f0a4e8/revisions/summary": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("limit") != "20" || r.URL.Query().Has("before") {
				t.Errorf("query = %q", r.URL.RawQuery)
			}
			respondJSON(map[string]any{
				"current_revision_id": "rev_3",
				"revisions": []any{
					historyChange(3, "1.0.0", "Alex", "Go back to 1.0.0"),
					historyChange(2, "1.1.0", "Sam", "Add a weekly digest"),
					historyChange(1, "1.0.0", "Alex", "Deploy v1.0.0"),
				},
			})(w, r)
		},
	})
	out := captureStdout(t, func() { cmdHistory([]string{"g_c7d2f0a4e8"}) })
	want := "" +
		"VERSION  DATE              AUTHOR  MESSAGE\n" +
		"1.0.0 *  2026-11-03 09:30  Alex    Go back to 1.0.0\n" +
		"1.1.0    2026-11-02 09:30  Sam     Add a weekly digest\n" +
		"1.0.0    2026-11-01 09:30  Alex    Deploy v1.0.0\n" +
		"\n* Current\n"
	if out != want {
		t.Fatalf("history output:\n%s\nwant:\n%s", out, want)
	}
}

func TestHistoryLimitStopsAtTheNewestChangesAndPointsToTheRest(t *testing.T) {
	proposalCLITest(t, map[string]http.HandlerFunc{
		"GET /api/deployments/g_c7d2f0a4e8/revisions/summary": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("limit") != "1" {
				t.Errorf("query = %q", r.URL.RawQuery)
			}
			respondJSON(map[string]any{
				"current_revision_id": "rev_9",
				"revisions":           []any{historyChange(2, "1.1.0", "Sam", "Line one\nline two\x1b[31m")},
				"next_before":         2,
			})(w, r)
		},
	})
	out := captureStdout(t, func() { cmdHistory([]string{"g_c7d2f0a4e8", "--limit", "1"}) })
	for _, want := range []string{
		"1.1.0    2026-11-02 09:30  Sam     Line one line two [31m\n",
		"\nOlder changes: telos history g_c7d2f0a4e8 --all\n",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("history output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "* Current") {
		t.Fatalf("history printed the current marker legend without a current row:\n%s", out)
	}
}

func TestHistoryAllReadsEveryPageAsJSON(t *testing.T) {
	proposalCLITest(t, map[string]http.HandlerFunc{
		"GET /api/deployments/g_c7d2f0a4e8/revisions/summary": func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Query().Get("before") {
			case "":
				respondJSON(map[string]any{
					"current_revision_id": "rev_2",
					"revisions":           []any{historyChange(2, "1.1.0", "Sam", "Add a weekly digest")},
					"next_before":         2,
				})(w, r)
			case "2":
				respondJSON(map[string]any{
					"current_revision_id": "rev_2",
					"revisions":           []any{historyChange(1, "1.0.0", "Alex", "Deploy v1.0.0")},
				})(w, r)
			default:
				t.Errorf("query = %q", r.URL.RawQuery)
			}
		},
	})
	out := captureStdout(t, func() { cmdHistory([]string{"g_c7d2f0a4e8", "--all", "--json"}) })
	var got struct {
		GoalID            string `json:"goal_id"`
		CurrentRevisionID string `json:"current_revision_id"`
		HasMore           bool   `json:"has_more"`
		Changes           []struct {
			ID         string `json:"id"`
			PackageRef string `json:"package_ref"`
		} `json:"changes"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	if got.GoalID != "g_c7d2f0a4e8" || got.CurrentRevisionID != "rev_2" || got.HasMore ||
		len(got.Changes) != 2 || got.Changes[1].PackageRef != "@acme/reading-list:1.0.0" {
		t.Fatalf("history JSON = %+v", got)
	}
}

func TestHistoryStopsWhenTheGoalChangesBetweenPages(t *testing.T) {
	proposalCLITest(t, map[string]http.HandlerFunc{
		"GET /api/deployments/g_c7d2f0a4e8/revisions/summary": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Has("before") {
				respondJSON(map[string]any{
					"current_revision_id": "rev_3",
					"revisions":           []any{historyChange(1, "1.0.0", "Alex", "Deploy v1.0.0")},
				})(w, r)
				return
			}
			respondJSON(map[string]any{
				"current_revision_id": "rev_2",
				"revisions":           []any{historyChange(2, "1.1.0", "Sam", "Add a weekly digest")},
				"next_before":         2,
			})(w, r)
		},
	})
	_, stderr, err := inferenceCLIProcess(t, "history", "g_c7d2f0a4e8", "--all")
	if want := "error: Goal g_c7d2f0a4e8 changed while reading its history; run telos history again\n"; err == nil || stderr != want {
		t.Fatalf("err=%v stderr=%q, want %q", err, stderr, want)
	}
}

func TestHistoryNamesAMissingGoal(t *testing.T) {
	proposalCLITest(t, map[string]http.HandlerFunc{
		"GET /api/deployments/g_missing/revisions/summary": respondError(http.StatusNotFound, "not_found", "Not found"),
	})
	_, stderr, err := inferenceCLIProcess(t, "history", "g_missing")
	if want := "error: Goal g_missing not found in personal\n"; err == nil || stderr != want {
		t.Fatalf("err=%v stderr=%q, want %q", err, stderr, want)
	}
}

func TestHistoryVersionFallsBackToTheWholeReference(t *testing.T) {
	for ref, want := range map[string]string{
		"@acme/reading-list:1.2.3": "1.2.3",
		"example":                  "example",
		"":                         "-",
	} {
		if got := historyVersion(ref); got != want {
			t.Errorf("historyVersion(%q) = %q, want %q", ref, got, want)
		}
	}
}

func TestHistoryPrintsNoChangesForAnEmptyHistory(t *testing.T) {
	proposalCLITest(t, map[string]http.HandlerFunc{
		"GET /api/deployments/g_c7d2f0a4e8/revisions/summary": respondJSON(map[string]any{
			"current_revision_id": "rev_1",
			"revisions":           []any{},
		}),
	})
	out := captureStdout(t, func() { cmdHistory([]string{"g_c7d2f0a4e8"}) })
	if out != "No changes.\n" {
		t.Fatalf("history output = %q", out)
	}
}

func TestHistoryRejectsBadArguments(t *testing.T) {
	configureLocalOnlyTest(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"history", "p_3f9a2b7c"}, "telos history takes a GOAL; p_3f9a2b7c is a proposal ID"},
		{[]string{"history", "c_4d7a1f0e"}, "telos history takes a GOAL; c_4d7a1f0e is a comment ID"},
		{[]string{"history", "local_abc"}, "telos history takes a Cloud Goal; local_abc is a local Goal"},
		{[]string{"history", "g_c7d2f0a4e8", "--all", "--limit", "5"}, "--all and --limit are mutually exclusive"},
		{[]string{"history", "g_c7d2f0a4e8", "--limit", "0"}, "--limit must be greater than zero"},
	} {
		_, stderr, err := inferenceCLIProcess(t, tc.args...)
		if err == nil || !strings.Contains(stderr, tc.want) {
			t.Fatalf("%v: err=%v stderr=%q, want %q", tc.args, err, stderr, tc.want)
		}
	}
}
