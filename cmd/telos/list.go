package main

import (
	"cmp"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/telos-org/telos/internal/cloud"
	"github.com/telos-org/telos/internal/config"
	"github.com/telos-org/telos/internal/runtimeclient"
	"github.com/telos-org/telos/internal/sessionapi"
)

// -- list ---------------------------------------------------------------------

func cmdList(args []string) {
	fs := newCommandFlagSet("list", `telos list [goals|proposals|comments] [--filter KEY=VALUE,...] [flags]

Find blocked cloud Goals:
  telos list --cloud --filter status=blocked

Find open comments on a proposal:
  telos list comments --filter proposal=p_3f9a2b7c,status=open`)
	filter := fs.String("filter", "", "Filter by status (proposals and comments also accept goal and author, and comments accept proposal)")
	limit := fs.Int("limit", 0, "Maximum number of results")
	wide := fs.Bool("wide", false, "Show child Goals and more columns")
	localOnly := fs.Bool("local", false, "Show only local Goals")
	cloudOnly := fs.Bool("cloud", false, "Show only Cloud Goals")
	jsonOut := fs.Bool("json", false, "JSON output")
	contextValue := cloudContextFlag(fs)
	parseFlags(fs, args)
	if fs.NArg() > 1 {
		requireArgCount(fs, 1, "at most one of goals, proposals, or comments")
	}
	kind := cmp.Or(fs.Arg(0), "goals")
	filters, err := parseListFilter(kind, *filter)
	if err != nil {
		exitUsage("%v", err)
	}
	if kind != "goals" && flagNamesSet(fs, "wide", "local", "cloud") {
		exitUsage("--wide, --local, and --cloud apply only to Goals.")
	}
	if *localOnly && *cloudOnly {
		fmt.Fprintln(os.Stderr, "error: Use --local or --cloud, not both.")
		os.Exit(2)
	}
	if *limit < 0 {
		fmt.Fprintln(os.Stderr, "error: --limit must be 0 or greater.")
		os.Exit(2)
	}
	contextOverride, err := cloudContextOverride(fs, *contextValue)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(2)
	}
	if contextOverride != "" && *localOnly {
		fmt.Fprintln(os.Stderr, "error: Use --context or --local, not both.")
		os.Exit(2)
	}
	switch kind {
	case "proposals":
		listProposals(cloudClient(contextOverride), filters, *limit, *jsonOut)
		return
	case "comments":
		listComments(cloudClient(contextOverride), filters, *limit, *jsonOut)
		return
	}
	status := filters.Get("status")

	if *cloudOnly || contextOverride != "" {
		listCloudSessions(contextOverride, *jsonOut, *limit, *wide, status)
		return
	}

	var sessions []sessionapi.Session
	rootScoped := false
	signedOut := false

	if !*localOnly {
		requestLimit := *limit
		if status != "" {
			requestLimit = 0
		}
		rootSessions, handled, err := rootListSessions(requestLimit)
		if handled {
			if err != nil {
				fmt.Fprintf(os.Stderr, "error: %v\n", err)
				os.Exit(1)
			}
			sessions = append(sessions, rootSessions...)
			rootScoped = true
		} else {
			cloudConfigured, err := config.IsConfigured()
			if err != nil {
				fmt.Fprintf(os.Stderr, "error: %v\n", err)
				os.Exit(1)
			}
			if cloudConfigured {
				listCloudSessions(contextOverride, *jsonOut, *limit, *wide, status)
				return
			}
			signedOut = true
			sessions = append(sessions, listLocalSessions()...)
		}
	} else {
		sessions = append(sessions, listLocalSessions()...)
	}

	effectiveWide := *wide || rootScoped
	candidates := visibleListSessions(sessions, effectiveWide)
	visible := withStatus(candidates, status, func(session sessionapi.Session) string { return displayRow(session).Status })
	visible = limited(visible, *limit)
	if *jsonOut {
		printJSON(map[string]any{"goals": goalJSONList(sessionapi.SessionListItems(visible))})
		return
	}

	if len(visible) == 0 {
		switch {
		case len(candidates) == 0 && len(sessions) > 0:
			fmt.Println("No top-level Goals. Use --wide to include child Goals.")
		case signedOut && len(sessions) == 0:
			fmt.Println("You're not logged in. Run `telos login` to see your Goals.")
		default:
			printEmptyGoalList(len(candidates), status)
		}
		return
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	if effectiveWide {
		fmt.Fprintln(w, "ID\tNAME\tTARGET\tSTATUS\tPARENT\tCOST\tSERVICE")
	} else {
		fmt.Fprintln(w, "ID\tNAME\tSTATUS\tSERVICE")
	}
	for _, sess := range visible {
		row := displayRow(sess)
		serviceURL := optionalSessionString(sess.ServiceURL)
		if effectiveWide {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				row.Session,
				row.Name,
				row.Target,
				row.Status,
				row.Parent,
				row.Cost,
				serviceURL,
			)
			continue
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n",
			row.Session,
			row.Name,
			row.Status,
			serviceURL,
		)
	}
	_ = w.Flush()
}

func rootListSessions(limit int) ([]sessionapi.Session, bool, error) {
	ctx, ok := rootSessionContext()
	if !ok {
		return nil, false, nil
	}
	sessions, err := runtimeclient.New(ctx.endpoint, ctx.token).ListSessions(limit, true)
	if err != nil {
		return nil, true, fmt.Errorf("root session list failed: %w", err)
	}
	return sessions, true, nil
}

func listLocalSessions() []sessionapi.Session {
	sessions, err := store().List()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: Couldn't list local Goals: %v\n", err)
		os.Exit(1)
	}
	return sessions
}

func visibleListSessions(sessions []sessionapi.Session, wide bool) []sessionapi.Session {
	if wide {
		return sessions
	}
	visible := make([]sessionapi.Session, 0, len(sessions))
	for _, session := range sessions {
		if session.ParentSessionID == nil || *session.ParentSessionID == "" {
			visible = append(visible, session)
		}
	}
	return visible
}

// limited returns the first limit items, or all of them when limit is 0.
func limited[T any](items []T, limit int) []T {
	if limit > 0 && len(items) > limit {
		return items[:limit]
	}
	return items
}

func printEmptyGoalList(beforeFilter int, status string) {
	if beforeFilter == 0 {
		fmt.Println("No Goals.")
		return
	}
	fmt.Printf("No Goals match status=%s.\n", strings.ReplaceAll(status, ",", ",status="))
}

// withStatus keeps the items whose status is one of the comma-separated
// statuses, or all when it's "".
func withStatus[T any](items []T, status string, statusOf func(T) string) []T {
	if status == "" {
		return items
	}
	kept := make([]T, 0, len(items))
	for _, item := range items {
		if slices.Contains(strings.Split(status, ","), statusOf(item)) {
			kept = append(kept, item)
		}
	}
	return kept
}

func listCloudSessions(contextOverride string, jsonOut bool, limit int, wide bool, status string) {
	control, err := cloud.ControlClientForContext(contextOverride)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	list := control.ListSessions
	if wide {
		list = control.ListSessionsWithBilling
	}
	candidates, err := list()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	cloudSessions := withStatus(candidates, status, cloudSessionDisplayStatus)
	cloudSessions = limited(cloudSessions, limit)
	var costs []*goalCost
	if wide {
		costs = goalCosts(control, cloudSessions)
	}
	if jsonOut {
		sessions := make([]cloudSessionJSON, 0, len(cloudSessions))
		for index := range cloudSessions {
			record := newCloudSessionJSON(&cloudSessions[index])
			if costs != nil {
				record.Cost = costs[index]
			}
			sessions = append(sessions, record)
		}
		printJSON(map[string]any{
			"context": control.ContextName(),
			"goals":   sessions,
		})
		return
	}
	if len(cloudSessions) == 0 {
		printEmptyGoalList(len(candidates), status)
		return
	}
	if wide {
		printSummaryField(os.Stdout, "Context", control.ContextName())
		fmt.Println()
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	if wide {
		fmt.Fprintln(w, "ID\tNAME\tSTATUS\tREVISION\tPACKAGE\tRUNTIME\tMODEL\tSERVICE\tCLOUD\tINFERENCE")
	} else {
		fmt.Fprintln(w, "ID\tNAME\tSTATUS\tSERVICE")
	}
	for index, session := range cloudSessions {
		serviceURL := optionalSessionString(session.ServiceURL)
		if wide {
			cloudSpend, inference := costCells(costs[index])
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				session.ID,
				session.Name,
				cloudSessionStatusCell(session),
				orDash(revisionNumber(session)),
				orDash(session.PackageRef),
				optionalSessionString(session.RuntimeVersion),
				orDash(cloudSessionModel(session)),
				serviceURL,
				cloudSpend,
				inference,
			)
			continue
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n",
			session.ID,
			session.Name,
			cloudSessionStatusCell(session),
			serviceURL,
		)
	}
	_ = w.Flush()
}

func optionalSessionString(value *string) string {
	if value == nil || *value == "" {
		return "-"
	}
	return *value
}

func sessionName(sess sessionapi.Session) string {
	if sess.SpecName != nil && *sess.SpecName != "" {
		return *sess.SpecName
	}
	return "-"
}

func sessionParent(sess sessionapi.Session) string {
	if sess.ParentSessionID != nil && *sess.ParentSessionID != "" {
		return *sess.ParentSessionID
	}
	return "-"
}

func isTopLevelSession(sess sessionapi.Session) bool {
	return sess.ParentSessionID == nil || *sess.ParentSessionID == ""
}

func sessionCost(sess sessionapi.Session) string {
	if sess.TotalCostUSD == nil {
		return "-"
	}
	return fmt.Sprintf("$%.2f", *sess.TotalCostUSD)
}

func sessionServiceURL(sess sessionapi.Session) string {
	if sess.ServiceURL != nil && *sess.ServiceURL != "" {
		return *sess.ServiceURL
	}
	return ""
}

func sessionResult(sess sessionapi.Session) string {
	if sess.Result != nil && *sess.Result != "" {
		return *sess.Result
	}
	if result := latestEpochString(sess, "result"); result != "" {
		return result
	}
	if sess.Status.IsTerminal() {
		return string(sess.Status)
	}
	return "active"
}

func latestEpochString(sess sessionapi.Session, key string) string {
	if len(sess.Epochs) == 0 {
		return ""
	}
	value, ok := sess.Epochs[len(sess.Epochs)-1][key]
	if !ok || value == nil {
		return ""
	}
	if typed, ok := value.(string); ok {
		return typed
	}
	return fmt.Sprint(value)
}

// listFilters are the --filter keys each kind of listing takes.
var listFilters = map[string][]string{
	"goals":     {"status"},
	"proposals": {"goal", "status", "author"},
	"comments":  {"goal", "proposal", "status", "author"},
}

// parseListFilter reads --filter KEY=VALUE,... for a kind of listing.
func parseListFilter(kind, raw string) (url.Values, error) {
	keys, ok := listFilters[kind]
	if !ok {
		return nil, fmt.Errorf("Unknown listing %q. Use goals, proposals, or comments.", kind)
	}
	filters := url.Values{}
	if strings.TrimSpace(raw) == "" {
		return filters, nil
	}
	for _, pair := range strings.Split(raw, ",") {
		key, value, _ := strings.Cut(pair, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if !slices.Contains(keys, key) {
			return nil, fmt.Errorf("%s can't be filtered by %q. Use %s.", kind, key, strings.Join(keys, ", "))
		}
		if value == "" {
			return nil, fmt.Errorf("--filter %s needs a value, as in %s=VALUE.", key, key)
		}
		switch {
		case key == "status":
			// telos list prints statuses capitalized, such as Pending; a
			// repeated status matches any of them.
			filters.Set(key, strings.Join(append(filters[key], strings.ToLower(value)), ","))
		case filters.Has(key):
			return nil, fmt.Errorf("--filter takes %s only once.", key)
		default:
			filters.Set(key, value)
		}
	}
	return filters, nil
}

func listProposals(control *cloud.Client, filters url.Values, limit int, jsonOut bool) {
	proposals, err := control.ListProposals(filters, limit)
	if err != nil {
		exitWithError(err)
	}
	proposals = limited(proposals, limit)
	if jsonOut {
		printJSON(map[string]any{"context": control.ContextName(), "proposals": proposals})
		return
	}
	if len(proposals) == 0 {
		fmt.Println("No proposals.")
		return
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tTITLE\tSTATUS\tUPDATED")
	for _, proposal := range proposals {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", proposal.ID, proposal.Title, proposalStatus(proposal.Status), orDash(ago(proposal.UpdatedAt)))
	}
	_ = w.Flush()
}

func listComments(control *cloud.Client, filters url.Values, limit int, jsonOut bool) {
	proposalID, goalID := filters.Get("proposal"), filters.Get("goal")
	if proposalID == "" && goalID == "" {
		exitUsage("telos list comments requires --filter goal=GOAL or --filter proposal=PROPOSAL.")
	}
	comments, err := control.ListComments(filters)
	if err != nil {
		exitWithError(err)
	}
	comments = limited(comments, limit)
	if jsonOut {
		printJSON(map[string]any{"context": control.ContextName(), "comments": comments})
		return
	}
	if len(comments) == 0 {
		fmt.Println("No comments.")
		return
	}
	texts, err := commentTexts(control, proposalID, goalID, comments)
	if err != nil {
		exitWithError(err)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tAUTHOR\tON\tREPLIES")
	for _, comment := range comments {
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\n", comment.ID, comment.Author.Label(), orDash(commentLocation(comment.Anchor, texts)), len(comment.Replies))
	}
	_ = w.Flush()
}

// commentTexts returns the files that comments on a proposal, or else on a
// Goal, quote.
func commentTexts(control *cloud.Client, proposalID, goalID string, comments []cloud.Comment) (fileTexts, error) {
	if proposalID == "" {
		return goalTexts(control, goalID, commentPaths(comments))
	}
	proposal, err := control.GetProposal(proposalID)
	if err != nil {
		return fileTexts{}, err
	}
	return proposalCommentTexts(control, proposal, commentPaths(comments))
}
