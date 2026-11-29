package cloud

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
)

// GoalChange is one accepted change to a Goal: the package it deployed, who
// made it, when, and why.
type GoalChange struct {
	ID         string `json:"id"`
	Sequence   int    `json:"sequence"`
	PackageRef string `json:"package_ref"`
	Message    string `json:"message"`
	CreatedBy  struct {
		Subject string  `json:"subject"`
		Name    *string `json:"name"`
	} `json:"created_by"`
	CommittedAt string `json:"committed_at"`
}

// GoalHistoryPage is a newest-first page of a Goal's accepted changes.
// NextBefore is the cursor for the next, older page.
type GoalHistoryPage struct {
	CurrentRevisionID string       `json:"current_revision_id"`
	Changes           []GoalChange `json:"revisions"`
	NextBefore        *int         `json:"next_before"`
}

// GoalHistory reads one page of a Goal's accepted changes, newest first.
// before is the cursor from the previous page, or 0 for the newest page.
func (c *Client) GoalHistory(ctx context.Context, goalID string, limit, before int) (*GoalHistoryPage, error) {
	query := url.Values{"limit": {strconv.Itoa(limit)}}
	if before > 0 {
		query.Set("before", strconv.Itoa(before))
	}
	page, err := getJSONWithRetry[GoalHistoryPage](ctx, c,
		"/api/deployments/"+url.PathEscape(goalID)+"/revisions/summary?"+query.Encode())
	if err != nil {
		return nil, err
	}
	if page.CurrentRevisionID == "" || page.Changes == nil {
		return nil, fmt.Errorf("Cloud returned invalid Goal history")
	}
	previous := before
	for _, change := range page.Changes {
		if change.ID == "" || change.Sequence <= 0 || (previous > 0 && change.Sequence >= previous) {
			return nil, fmt.Errorf("Cloud returned unordered or invalid Goal history")
		}
		previous = change.Sequence
	}
	if page.NextBefore != nil && (len(page.Changes) == 0 || *page.NextBefore > previous) {
		return nil, fmt.Errorf("Cloud returned an invalid Goal history cursor")
	}
	return page, nil
}
