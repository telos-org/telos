package main

import (
	"fmt"
	"slices"
	"strings"

	internaldiff "github.com/rogpeppe/go-internal/diff"
	"github.com/telos-org/telos/internal/cloud"
	"github.com/telos-org/telos/internal/spec"
)

// commentAction is something telos comment COMMENT ACTION does.
type commentAction struct {
	name, receipt string
	needsText     bool
	run           func(control *cloud.Client, id, text string) error
}

var commentActions = []commentAction{
	{"reply", "Replied to", true, func(control *cloud.Client, id, text string) error {
		return control.ReplyToComment(id, text)
	}},
	{"edit", "Edited", true, func(control *cloud.Client, id, text string) error {
		return control.EditComment(id, cloud.CommentEdit{Body: &text})
	}},
	{"resolve", "Resolved", false, func(control *cloud.Client, id, _ string) error {
		return control.EditComment(id, cloud.CommentEdit{Resolved: new(true)})
	}},
	{"reopen", "Reopened", false, func(control *cloud.Client, id, _ string) error {
		return control.EditComment(id, cloud.CommentEdit{Resolved: new(false)})
	}},
	{"delete", "Deleted", false, func(control *cloud.Client, id, _ string) error {
		return control.DeleteComment(id)
	}},
}

// commentActionNames lists the actions as "reply, edit, …, or delete".
func commentActionNames() string {
	names := make([]string, len(commentActions))
	for index, action := range commentActions {
		names[index] = action.name
	}
	return strings.Join(names[:len(names)-1], ", ") + ", or " + names[len(names)-1]
}

// commentTarget is where a new comment goes: a line, a field, or, on a
// proposal only, the whole thing.
type commentTarget struct {
	file  string
	line  int
	old   bool
	field string
}

func cmdComment(args []string) {
	fs := newCommandFlagSet("comment", `telos comment GOAL|PROPOSAL -m TEXT [--file PATH --line N [--old] | --field NAME] [flags]
       telos comment COMMENT reply|edit -m TEXT [flags]
       telos comment COMMENT resolve|reopen|delete [flags]

Comment on a specific line:
  telos comment p_3f9a2b7c --line 12 -m "Which time zone should we use?"

Reply to that comment:
  telos comment c_4d7a1f0e reply -m "Use the reader's time zone."`)
	text := fs.String("message", "", "Comment text")
	fs.StringVar(text, "m", "", "Same as --message")
	file := fs.String("file", specFile, "File to comment on, with --line")
	line := fs.Int("line", 0, "Line to comment on, numbered as in the proposal's files (telos pull PROPOSAL)")
	old := fs.Bool("old", false, "Comment on a line the proposal removes, by its old number")
	field := fs.String("field", "", "Spec frontmatter field to comment on, such as interval or network")
	contextValue := cloudContextFlag(fs)
	parseFlags(fs, args)
	contextOverride, err := cloudContextOverride(fs, *contextValue)
	if err != nil {
		exitUsage("%v", err)
	}
	if fs.NArg() == 0 {
		requireArgCount(fs, 1, "a GOAL, PROPOSAL, or COMMENT")
	}
	id := fs.Arg(0)
	anchorSet := flagNamesSet(fs, "file", "line", "old")
	fieldSet := flagNameSet(fs, "field")
	*text = strings.TrimSpace(*text)

	if isCommentID(id) {
		requireArgCount(fs, 2, "COMMENT and one of "+commentActionNames())
		index := slices.IndexFunc(commentActions, func(action commentAction) bool { return action.name == fs.Arg(1) })
		if index < 0 {
			exitUsage("Unknown action %q. Use %s.", fs.Arg(1), commentActionNames())
		}
		action := commentActions[index]
		switch {
		case anchorSet || fieldSet:
			exitUsage("--file, --line, --old, and --field apply only to a new comment.")
		case action.needsText && *text == "":
			exitUsage("%s requires -m TEXT.", action.name)
		case !action.needsText && flagNamesSet(fs, "m", "message"):
			exitUsage("%s doesn't take -m.", action.name)
		}
		if err := action.run(cloudClient(contextOverride), id, *text); err != nil {
			exitWithError(ruleError(err, ""))
		}
		fmt.Printf("%s %s.\n", action.receipt, id)
		return
	}

	requireArgCount(fs, 1, "one GOAL or PROPOSAL")
	switch {
	case *text == "":
		exitUsage("-m TEXT is required.")
	case anchorSet && fieldSet:
		exitUsage("Use --file and --line, or --field, not both.")
	case anchorSet && *line == 0:
		exitUsage("--file and --old require --line N.")
	case !isProposalID(id) && !anchorSet && !fieldSet:
		exitUsage("To comment on a Goal, use --file and --line, or --field. Only proposals support comments on the whole proposal.")
	case !isProposalID(id) && *old:
		exitUsage("--old applies only to a proposal.")
	}
	target := commentTarget{line: *line, old: *old, field: *field}
	if anchorSet {
		target.file = *file
	}
	comment, location, err := createComment(cloudClient(contextOverride), id, *text, target)
	if err != nil {
		exitWithError(ruleError(err, ""))
	}
	fmt.Printf("Commented on %s (%s).\n", location, comment.ID)
}

// createComment comments on a Goal or a proposal and returns what the comment
// is on, such as "SPEC.md line 14".
func createComment(control *cloud.Client, id, text string, target commentTarget) (*cloud.Comment, string, error) {
	body := cloud.CommentCreate{Body: text}
	var texts fileTexts
	var err error
	if isProposalID(id) {
		proposal, err := control.GetProposal(id)
		if err != nil {
			return nil, "", err
		}
		var paths []string
		if target.file != "" && !target.old {
			paths = []string{target.file}
		}
		if texts, err = proposalCommentTexts(control, proposal, paths); err != nil {
			return nil, "", err
		}
		body.Proposal = id
		body.UpdateNumber = proposal.UpdateNumber
	} else {
		body.Goal = id
		if target.file != "" {
			if texts, err = goalTexts(control, id, []string{target.file}); err != nil {
				return nil, "", err
			}
		}
	}
	location := id
	switch {
	case target.field != "":
		// Cloud quotes the field's value itself.
		body.Anchor = &cloud.CommentAnchor{Path: specFile, Field: target.field}
		location = specFile + " " + target.field
	case target.file != "":
		if body.Anchor, err = sideLineAnchor(texts, target.file, target.line, target.old); err != nil {
			return nil, "", err
		}
		location = lineLocation(target.file, target.line, body.Anchor.Side)
	}
	comment, err := control.CreateComment(body)
	return comment, location, err
}

// cloudClient returns the Cloud client for a context, or exits when signed
// out.
func cloudClient(contextOverride string) *cloud.Client {
	if err := requireCloudLogin(); err != nil {
		exitWithError(err)
	}
	control, err := cloud.ControlClientForContext(contextOverride)
	if err != nil {
		exitWithError(err)
	}
	return control
}

const (
	specFile = "SPEC.md"
	// anchorContext is how many characters around a quoted line a comment
	// keeps, so Cloud and Web can find the line again after edits.
	anchorContext = 64
	// maxQuote is Cloud's limit on a comment's quote.
	maxQuote = 2000
)

// fileTexts holds each file's text by package path on both sides of a
// change. A Goal's current files are its new side.
type fileTexts struct {
	old, new map[string]string
}

func (t fileTexts) side(side string) map[string]string {
	if side == "old" {
		return t.old
	}
	return t.new
}

// proposalTexts returns the files a proposal changes, and its spec, as they
// were and as it proposes them.
func proposalTexts(proposal *cloud.Proposal) fileTexts {
	texts := fileTexts{old: map[string]string{}, new: map[string]string{}}
	preview := proposal.Preview
	if preview == nil {
		return texts
	}
	texts.new[specFile] = preview.ProposedSpec
	if preview.BaseSpec != nil {
		texts.old[specFile] = *preview.BaseSpec
	}
	for _, file := range preview.Files {
		if file.BaseText != nil {
			texts.old[file.Path] = *file.BaseText
		}
		if file.ProposedText != nil {
			texts.new[file.Path] = *file.ProposedText
		}
	}
	return texts
}

// proposalCommentTexts is proposalTexts plus the text of the files at paths
// that the proposal doesn't change, read from its bundle with only the skills
// those files are in.
func proposalCommentTexts(control *cloud.Client, proposal *cloud.Proposal, paths []string) (fileTexts, error) {
	texts := proposalTexts(proposal)
	var missing []string
	for _, path := range paths {
		if _, ok := texts.new[path]; !ok {
			missing = append(missing, path)
		}
	}
	if len(missing) == 0 {
		return texts, nil
	}
	pkg, err := proposalPackage(control, proposal.ID)
	if err != nil {
		return texts, err
	}
	files, err := packageTexts(pkg, proposalSkillFetcher(control, proposal.ID), missing)
	if err != nil {
		return texts, err
	}
	for _, path := range missing {
		if text, ok := files[path]; ok {
			texts.new[path] = text
		}
	}
	return texts, nil
}

// commentPaths returns the files that line comments quote on the new side.
func commentPaths(comments []cloud.Comment) []string {
	var paths []string
	for _, comment := range comments {
		if anchor := comment.Anchor; anchor != nil && anchor.Field == "" && anchor.Side != "old" {
			paths = append(paths, anchor.Path)
		}
	}
	return paths
}

// goalTexts returns the text of each file at paths in a Goal's current
// revision, and of its other files that need no download.
func goalTexts(control *cloud.Client, goalID string, paths []string) (fileTexts, error) {
	if len(paths) == 0 {
		return fileTexts{new: map[string]string{}}, nil
	}
	pkg, err := packageForSession(control, goalID)
	if err != nil {
		return fileTexts{}, err
	}
	files, err := packageTexts(pkg, registrySkillFetcher(control), paths)
	return fileTexts{new: files}, err
}

// packageTexts verifies pkg and returns its files' text, fetching only the
// registry skills that paths are in.
func packageTexts(pkg *pulledPackage, fetch spec.ApplyPackageSkillFetcher, paths []string) (map[string]string, error) {
	if _, err := verifiedPackageSpec(pkg); err != nil {
		return nil, err
	}
	var skills []string
	for _, path := range paths {
		if rest, ok := strings.CutPrefix(path, "skills/"); ok {
			skill, _, _ := strings.Cut(rest, "/")
			skills = append(skills, skill)
		}
	}
	files, err := spec.ApplyPackageFiles(pkg.data, fetch, skills)
	if err != nil {
		return nil, err
	}
	texts := make(map[string]string, len(files))
	for path, data := range files {
		texts[path] = string(data)
	}
	return texts, nil
}

// sideLineAnchor quotes a line of file on the new side of texts, or with old
// on the old side, where it must be a line the change removes.
func sideLineAnchor(texts fileTexts, file string, line int, old bool) (*cloud.CommentAnchor, error) {
	side := "new"
	if old {
		side = "old"
		removed := slices.ContainsFunc(diffLines(texts.old[file], texts.new[file]), func(row diffLine) bool {
			return row.mark == '-' && row.old == line
		})
		if !removed {
			return nil, fmt.Errorf("%s line %d isn't a line the proposal removes. For --old, use a removed line number from telos describe.", file, line)
		}
	}
	anchor, err := lineAnchor(texts.side(side), file, line)
	if err != nil {
		return nil, err
	}
	anchor.Side = side
	return anchor, nil
}

// lineAnchor quotes line (counting from 1) of file, with the text around it.
// A line longer than Cloud's quote limit is quoted from its start.
func lineAnchor(files map[string]string, file string, line int) (*cloud.CommentAnchor, error) {
	text, ok := files[file]
	if !ok {
		return nil, fmt.Errorf("%s isn't in the files you can comment on.", file)
	}
	lines := strings.Split(text, "\n")
	if line < 1 || line > len(lines) {
		return nil, fmt.Errorf("%s has no line %d.", file, line)
	}
	quote := firstRunes(strings.TrimSuffix(lines[line-1], "\r"), maxQuote)
	if strings.TrimSpace(quote) == "" {
		return nil, fmt.Errorf("%s line %d is blank. Comment on a line with text.", file, line)
	}
	start := 0
	for _, before := range lines[:line-1] {
		start += len(before) + 1
	}
	return &cloud.CommentAnchor{
		Path:   file,
		Quote:  quote,
		Prefix: lastRunes(text[:start], anchorContext),
		Suffix: firstRunes(text[start+len(quote):], anchorContext),
	}, nil
}

// commentLocation names what a comment is on, such as "SPEC.md line 14", by
// finding its quote in texts; "" for a comment on a whole proposal.
func commentLocation(anchor *cloud.CommentAnchor, texts fileTexts) string {
	if anchor == nil {
		return ""
	}
	if anchor.Field != "" {
		return anchor.Path + " " + anchor.Field
	}
	return lineLocation(anchor.Path, lineOf(texts.side(anchor.Side)[anchor.Path], anchor), anchor.Side)
}

func lineLocation(file string, line int, side string) string {
	if line == 0 {
		return file
	}
	location := fmt.Sprintf("%s line %d", file, line)
	if side == "old" {
		location += " (old)"
	}
	return location
}

// lineOf returns the line, counting from 1, where anchor's quote starts in
// text, preferring the place its surrounding text matches; 0 when the quote
// is gone.
func lineOf(text string, anchor *cloud.CommentAnchor) int {
	at := strings.Index(text, anchor.Prefix+anchor.Quote+anchor.Suffix)
	if at >= 0 {
		at += len(anchor.Prefix)
	} else {
		at = strings.Index(text, anchor.Quote)
	}
	if at < 0 {
		return 0
	}
	return strings.Count(text[:at], "\n") + 1
}

func firstRunes(text string, n int) string {
	runes := []rune(text)
	return string(runes[:min(n, len(runes))])
}

func lastRunes(text string, n int) string {
	runes := []rune(text)
	return string(runes[max(len(runes)-n, 0):])
}

// diffLine is one line of a file's changes with its old and new line
// numbers, 0 on the side it isn't on, and its mark: ' ', '-', or '+'. A zero
// diffLine separates hunks.
type diffLine struct {
	old, new int
	mark     byte
	text     string
}

// diffLines returns what changed between old and new, with context.
func diffLines(old, new string) []diffLine {
	var lines []diffLine
	oldLine, newLine := 0, 0
	for _, line := range strings.Split(string(internaldiff.Diff("old", []byte(old), "new", []byte(new))), "\n") {
		if strings.HasPrefix(line, "@@") {
			if oldLine+newLine > 0 {
				lines = append(lines, diffLine{})
			}
			var oldCount, newCount int
			_, _ = fmt.Sscanf(line, "@@ -%d,%d +%d,%d @@", &oldLine, &oldCount, &newLine, &newCount)
			continue
		}
		if oldLine+newLine == 0 || line == "" || !strings.ContainsRune(" -+", rune(line[0])) {
			continue
		}
		row := diffLine{mark: line[0], text: line[1:]}
		if row.mark != '+' {
			row.old = oldLine
			oldLine++
		}
		if row.mark != '-' {
			row.new = newLine
			newLine++
		}
		lines = append(lines, row)
	}
	return lines
}
