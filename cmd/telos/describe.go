package main

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/telos-org/telos/internal/cloud"
	"github.com/telos-org/telos/internal/sessionapi"
	"github.com/telos-org/telos/internal/spec"
)

// -- describe -----------------------------------------------------------------

func cmdDescribe(args []string) {
	fs := newCommandFlagSet("describe", "telos describe GOAL_ID|GOAL_NAME|PROPOSAL_ID [flags]")
	jsonOut := fs.Bool("json", false, "JSON output")
	contextValue := cloudContextFlag(fs)
	parseFlags(fs, args)
	contextOverride, err := cloudContextOverride(fs, *contextValue)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(2)
	}

	requireArgCount(fs, 1, "one GOAL or PROPOSAL")
	sessionID := fs.Arg(0)
	requireIDKind("describe", sessionID, "a GOAL or PROPOSAL", "goal", "proposal")
	if isProposalID(sessionID) {
		describeProposal(sessionID, *jsonOut, contextOverride)
		return
	}
	if err := validateCloudSessionContext(sessionID, contextOverride); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(2)
	}
	if contextOverride != "" {
		cloudSession, contextName, err := getCloudSessionForContext(sessionID, contextOverride)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		describeCloudGoal(cloudSession, contextName, contextOverride, *jsonOut)
		return
	}

	session, err := getSessionFromAnywhere(sessionID)
	if err == nil {
		if *jsonOut {
			printJSON(goalJSON(session))
			return
		}

		printSessionDescription(os.Stdout, *session)
		return
	}

	cloudSession, contextName, found, cloudErr := getCloudSessionIfConfigured(sessionID, "")
	if cloudErr != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", cloudErr)
		os.Exit(1)
	}
	if found {
		describeCloudGoal(cloudSession, contextName, "", *jsonOut)
		return
	}

	fmt.Fprintf(os.Stderr, "error: %v\n", err)
	os.Exit(1)
}

func describeCloudGoal(
	session *cloud.SessionRecord,
	contextName string,
	contextOverride string,
	jsonOut bool,
) {
	var control *cloud.Client
	if session.Billing == nil || billedByProvider(*session) {
		control, _ = cloud.ControlClientForContext(contextOverride)
	}
	if control != nil && session.Billing == nil {
		if withBilling, err := control.GetSessionWithBilling(session.ID); err == nil {
			session = withBilling
		}
	}
	cost := goalCosts(control, []cloud.SessionRecord{*session})[0]
	if jsonOut {
		printCloudSessionJSON(session, contextName, cost)
		return
	}
	printCloudSessionDescriptionForContext(os.Stdout, *session, contextName, cost)
}

// cloudSessionJSON is a Cloud Goal as describe and list print it. Callers
// read status, reason and message; the raw lifecycle state is left out.
type cloudSessionJSON struct {
	*cloud.SessionRecord
	// State and Billing stay nil so they hide the record's raw state and
	// billing, which cost presents.
	State   *string   `json:"state,omitempty"`
	Billing *struct{} `json:"billing,omitempty"`
	Status  string    `json:"status,omitempty"`
	Cost    *goalCost `json:"cost,omitempty"`
}

func newCloudSessionJSON(session *cloud.SessionRecord) cloudSessionJSON {
	return cloudSessionJSON{SessionRecord: session, Status: cloudSessionDisplayStatus(*session)}
}

func printCloudSessionJSON(
	session *cloud.SessionRecord,
	contextName string,
	cost *goalCost,
) {
	record := newCloudSessionJSON(session)
	record.Cost = cost
	printJSON(struct {
		cloudSessionJSON
		Context string `json:"context,omitempty"`
	}{
		cloudSessionJSON: record,
		Context:          contextName,
	})
}

func getCloudSession(sessionID, contextOverride string) (*cloud.SessionRecord, error) {
	session, _, err := getCloudSessionForContext(sessionID, contextOverride)
	return session, err
}

func getCloudSessionForContext(
	idOrName string,
	contextOverride string,
) (*cloud.SessionRecord, string, error) {
	control, err := cloud.ControlClientForContext(contextOverride)
	if err != nil {
		return nil, "", err
	}
	id := idOrName
	if spec.IsGoalName(idOrName) {
		id, err = visibleGoalID(control, idOrName)
		if err != nil {
			return nil, "", err
		}
	}
	session, err := control.GetSession(id)
	if err != nil {
		return nil, "", goalNotFound(err, id, control.ContextName())
	}
	return session, control.ContextName(), nil
}

// visibleGoalID resolves names against the same Goals as telos list, including
// Goals shared from another workspace. Only resolved IDs go to the detail route.
func visibleGoalID(control *cloud.Client, name string) (string, error) {
	goals, err := control.ListSessions()
	if err != nil {
		return "", err
	}
	var ids []string
	for _, goal := range goals {
		if goal.ID == name {
			return goal.ID, nil
		}
		if goal.Name == name {
			ids = append(ids, goal.ID)
		}
	}
	switch len(ids) {
	case 0:
		return "", fmt.Errorf("No Goal named %q in %s.", name, control.ContextName())
	case 1:
		return ids[0], nil
	default:
		slices.Sort(ids)
		return "", fmt.Errorf("Multiple Goals named %q in %s. Use one of these IDs: %s.", name, control.ContextName(), strings.Join(ids, ", "))
	}
}

func printCloudSessionDescription(out io.Writer, session cloud.SessionRecord) {
	printCloudSessionDescriptionForContext(out, session, "", nil)
}

func printCloudSessionDescriptionForContext(
	out io.Writer,
	session cloud.SessionRecord,
	contextName string,
	cost *goalCost,
) {
	printSummaryField(out, "Name", session.Name)
	printSummaryField(out, "Status", cloudSessionDisplayStatus(session))
	printSummaryField(out, "Goal", session.ID)
	printSummaryField(out, "Revision", revisionNumber(session))
	printCloudInferenceSummary(out, session)
	if contextName != "" {
		printSummaryField(out, "Context", contextName)
	}
	if session.ServiceURL != nil && strings.TrimSpace(*session.ServiceURL) != "" {
		printSummaryField(out, "Service", strings.TrimSpace(*session.ServiceURL))
	}
	printGoalCost(out, cost)
	if session.Reason != "" {
		printSummaryField(out, "Reason", session.Reason)
	}
	// TODO(jamesdoh0109): Remove once no control plane predates the message rename (true since November 2026).
	if message := cmp.Or(session.Message, session.StatusReason); message != "" {
		printSummaryField(out, "Message", message)
	}
	if at, err := time.Parse(time.RFC3339, session.LastRetryAt); err == nil {
		printSummaryField(out, "Last retry", formatRelative(time.Since(at))+" ago")
	}
	if at, err := time.Parse(time.RFC3339, session.NextRetryAt); err == nil {
		printSummaryField(out, "Next retry", "in "+formatRelative(time.Until(at)))
	}
}

// formatRelative renders a duration the way people say it: 45s, 3m, 2h.
func formatRelative(d time.Duration) string {
	switch d = max(d, 0); {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
}

// cloudSessionStatusCell is the STATUS column of telos list: the status, and
// its reason when it adds something, e.g. "blocked (CREDITS_EXHAUSTED)".
func cloudSessionStatusCell(session cloud.SessionRecord) string {
	status := cloudSessionDisplayStatus(session)
	if session.Reason == "" || strings.EqualFold(session.Reason, status) {
		return status
	}
	return fmt.Sprintf("%s (%s)", status, session.Reason)
}

func cloudSessionDisplayStatus(session cloud.SessionRecord) string {
	// TODO(rohangpta): Remove once every control plane sends status (Cloud has since August 2026).
	if session.Status != "" {
		return session.Status
	}
	return session.State
}

// revisionNumber is the Goal's current revision as people read it: its
// number in the Goal's history. --json also has the package digest.
func revisionNumber(session cloud.SessionRecord) string {
	if session.CurrentRevisionSequence == 0 {
		return ""
	}
	return strconv.Itoa(session.CurrentRevisionSequence)
}

// cloudSessionModel names a Goal's model the way --model selects it:
// telos/<tier> for managed inference, <connection-name>/<model-id> for a
// saved API key or subscription. Viewers who cannot see the connection name
// get the model ID and its source instead.
func cloudSessionModel(session cloud.SessionRecord) string {
	model := session.AgentModel
	summary := session.Inference
	if summary == nil {
		return model
	}
	if summary.Model != "" {
		model = summary.Model
	}
	if summary.Source == "managed" {
		if model == "" && summary.Tier != "" {
			model = "telos/" + summary.Tier
		}
		if model == "telos-bifrost/telos/default" || model == "telos-bifrost/telos/max" {
			model = strings.TrimPrefix(model, "telos-bifrost/")
		}
		return model
	}
	if model == "" {
		return ""
	}
	if summary.ConnectionName != "" {
		return summary.ConnectionName + "/" + model
	}
	return model + " (" + inferenceSourceLabel(summary.Source) + ")"
}

func printSessionDescription(out io.Writer, session sessionapi.Session) {
	row := displayRow(session)
	printSummaryField(out, "Name", row.Name)
	printSummaryField(out, "Target", row.Target)
	printSummaryField(out, "Status", row.Status)
	printSummaryField(out, "Goal", row.Session)
	if session.TotalCostUSD != nil {
		printSummaryField(out, "Cost", formatDetailCost(session.TotalCostUSD))
	}
	if session.CurrentSpecVersion != nil {
		printSummaryField(out, "Revision", fmt.Sprint(*session.CurrentSpecVersion))
	}
	if session.ParentSessionID != nil && *session.ParentSessionID != "" {
		printSummaryField(out, "Parent", *session.ParentSessionID)
	}
	if serviceURL := sessionServiceURL(session); serviceURL != "" {
		printSummaryField(out, "Service", serviceURL)
	}
	if session.Error != nil && strings.TrimSpace(*session.Error) != "" {
		printSummaryField(out, "Reason", strings.TrimSpace(*session.Error))
	}
}

func printCloudInferenceSummary(out io.Writer, session cloud.SessionRecord) {
	if model := cloudSessionModel(session); model != "" {
		printSummaryField(out, "Model", model)
	}
	if session.AgentThinking != "" {
		printSummaryField(out, "Thinking", session.AgentThinking)
	}
}

func printSummaryField(out io.Writer, label string, value string) {
	fmt.Fprintf(out, "%-9s %s\n", label, orDash(value))
}

func printDetailField(out io.Writer, label string, value string) {
	fmt.Fprintf(out, "  %-14s %s\n", label, orDash(value))
}

func orDash(value string) string {
	if value == "" {
		return "-"
	}
	return value
}

// describeProposal shows a proposal's details and reviews. Its changes are
// its files: telos pull PROPOSAL downloads them.
func describeProposal(id string, jsonOut bool, contextOverride string) {
	control := cloudClient(contextOverride)
	proposal, err := control.GetProposal(id)
	if err != nil {
		exitWithError(err)
	}
	history, err := control.ProposalHistory(id)
	if err != nil {
		exitWithError(err)
	}
	reviews := currentReviews(history.Reviews, proposal.UpdateNumber)
	if jsonOut {
		printJSON(map[string]any{"proposal": proposal, "reviews": reviews})
		return
	}
	printProposal(os.Stdout, proposal, reviews)
}

// currentReviews returns each reviewer's standing verdict on the latest
// update, in the order they first reviewed it.
func currentReviews(events []cloud.ProposalReview, updateNumber int) []cloud.ProposalReview {
	var reviews []cloud.ProposalReview
	for _, event := range events {
		if event.UpdateNumber != updateNumber {
			continue
		}
		reviews = slices.DeleteFunc(reviews, func(review cloud.ProposalReview) bool {
			return review.Reviewer.Subject == event.Reviewer.Subject
		})
		if event.Verdict != nil {
			reviews = append(reviews, event)
		}
	}
	return reviews
}

func printProposal(out io.Writer, proposal *cloud.Proposal, reviews []cloud.ProposalReview) {
	printSummaryField(out, "Title", proposal.Title)
	printSummaryField(out, "Status", proposalStatus(proposal.Status))
	printSummaryField(out, "Goal", fmt.Sprintf("%s (%s)", proposal.GoalName, proposal.Goal))
	if label, ok := map[string]string{"redeploy": "Redeploys", "restore": "Restores"}[proposal.Action]; ok {
		printSummaryField(out, label, proposal.SourceRevisionID)
	}
	printSummaryField(out, "Updated", ago(proposal.UpdatedAt))
	if len(reviews) > 0 {
		fmt.Fprintln(out, "\nReviews")
		for _, review := range reviews {
			fmt.Fprintf(out, "  %s  %s\n", review.Reviewer.Label(), *review.Verdict)
		}
	}
}

// proposalStatus capitalizes an API status for people: pending is Pending.
func proposalStatus(status string) string {
	if status == "" {
		return ""
	}
	return strings.ToUpper(status[:1]) + status[1:]
}

// ago says how long ago a Cloud timestamp was, such as "2m ago".
func ago(timestamp string) string {
	at, err := time.Parse(time.RFC3339, timestamp)
	if err != nil {
		return ""
	}
	return formatRelative(time.Since(at)) + " ago"
}
