package sessionapi

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// A person pauses a goal with a message, may run commands in its workspace
// (exec.go), then resumes it with a message. Both messages reach the agents
// as notes: in the transcript, in the evidence, and in the next task of each
// agent role. The pause window is the manifest's Intervention. Admitting a
// command and closing the window both happen under the root manifest's file
// lock, which every process takes, so a resume note counts every command.

// agentRoles are the roles that are each given every note.
var agentRoles = []string{"prover", "verifier"}

// NoteEvent is a person's note for a root session's agents. Where locates the
// transcript and evidence; Text is the transcript entry after its Source.
type NoteEvent struct {
	Where    SpecUpdateEvent
	Source   string // pause or resume
	Operator string
	Message  string
	Text     string
}

// refusal is a request telosd will not carry out: its kind, such as
// ErrConflict, and the sentence that says why.
type refusal struct {
	kind   error
	detail string
}

func (e refusal) Error() string { return e.detail }
func (e refusal) Unwrap() error { return e.kind }

// ErrInvalidRequest is returned for a request body telosd cannot accept.
var ErrInvalidRequest = errors.New("invalid request")

// ErrTooLarge is returned for a request over one of telosd's size limits.
var ErrTooLarge = errors.New("too large")

// validate checks a note: none, or a message of at most 4,000 characters from
// an operator. A pause note also names its pause window.
func (n Note) validate(pausing bool) error {
	switch {
	case n.Message == "" && n.Operator == "" && n.PauseID == "":
		return nil
	case strings.TrimSpace(n.Message) == "" || n.Operator == "":
		return refusal{ErrInvalidRequest, "A note needs both message and operator."}
	case utf8.RuneCountInString(n.Message) > noteMessageMaxRunes:
		return refusal{ErrInvalidRequest, fmt.Sprintf("The message can be at most %d characters.", noteMessageMaxRunes)}
	case pausing && n.PauseID == "":
		return refusal{ErrInvalidRequest, "A pause note needs pause_id."}
	}
	return nil
}

// Pause sets the operator's pause on a root session. Agents stop while it is
// on, so pausing also clears a retrying issue: paused agents are not retrying,
// and a worker waiting out a retry sees its goal changed even if the pause
// lifts before its next check.
//
// A note opens the pause window it names, or adds to it when it is already
// open; its commands stay. Lifting the pause leaves any window open.
func (fs *FileStore) Pause(id string, paused bool, note Note) (*Session, error) {
	if err := note.validate(true); err != nil {
		return nil, err
	}
	if !paused && note.Message != "" {
		return nil, refusal{ErrInvalidRequest, "A note goes only with pausing."}
	}
	return fs.mutateRoot(id, func(m *Manifest) error {
		m.Paused = paused
		if paused && m.Issue != nil && m.Issue.Status == IssueRetrying {
			m.Issue = nil
		}
		if note.Message == "" {
			return nil
		}
		now := noteTime()
		switch in := m.Intervention; {
		case in == nil:
			log, err := execLogPath(m)
			if err != nil {
				return err
			}
			m.Intervention = &Intervention{PauseID: note.PauseID, PausedAt: now, Log: log}
		case in.PauseID == note.PauseID:
		case note.PauseID < in.PauseID: // Cloud's pause IDs are the times it paused
			return refusal{ErrConflict, "A newer pause is open. Pause the goal again."}
		case commandsRunning(fs.sessionDir(id), in):
			return refusal{ErrConflict, "A command from an earlier pause is still running. Wait for it to finish, then pause again."}
		default:
			// A newer pause takes over a window Cloud no longer knows, such
			// as one a delayed request opened, with the commands run in it.
			in.PauseID = note.PauseID
		}
		return fs.leaveNote(id, m, "pause", note, now, "")
	})
}

// Resume clears a blocked issue so agents work on the spec again, and closes
// the pause window the note names, leaving the agents a handoff note. It
// refuses while a command runs. It leaves the pause alone: PUT .../pause owns
// that, so an account hold Cloud keeps on survives a Resume. If the note
// cannot be written, nothing changes.
func (fs *FileStore) Resume(id string, note Note) (*Session, error) {
	if err := note.validate(false); err != nil {
		return nil, err
	}
	return fs.mutateRoot(id, func(m *Manifest) error {
		in, handoff, now := m.Intervention, "", noteTime()
		if in != nil {
			if note.PauseID != in.PauseID {
				return refusal{ErrConflict, "This goal was paused again. Resume the latest pause."}
			}
			if commandsRunning(fs.sessionDir(id), in) {
				return refusal{ErrConflict, "A command is still running. Wait for it to finish, then resume."}
			}
			settleLost(in)
			handoff = handoffSummary(in, now)
		}
		if note.Message != "" {
			if err := fs.leaveNote(id, m, "resume", note, now, handoff); err != nil {
				return err
			}
		}
		m.Intervention = nil
		if m.Issue.Blocked() {
			m.Issue = nil
		}
		return nil
	})
}

// handoffSummary tells the agents what happened in the pause window: when,
// and which commands ran, including those whose outcome telosd lost.
func handoffSummary(in *Intervention, now string) string {
	summary := fmt.Sprintf("Paused from %s to %s.", in.PausedAt, now)
	if len(in.Commands) == 0 {
		return summary + " No commands ran while the agents were paused."
	}
	var completed, unknown, ids []string
	for _, c := range in.Commands {
		ids = append(ids, c.ID)
		if c.Outcome == "unknown" {
			unknown = append(unknown, c.ID)
		} else {
			completed = append(completed, c.ID)
		}
	}
	summary += fmt.Sprintf(" Commands completed while the agents were paused: %d.", len(completed))
	if len(unknown) > 0 {
		summary += fmt.Sprintf(" Commands whose outcome is unknown, since telosd lost track of them: %s.", strings.Join(unknown, ", "))
	}
	return summary + fmt.Sprintf(" Their records are the lines of `%s` with these ids: %s. "+
		"Each has an admitted line, with argv and stdin, then a completed line, with exit_code, stdout and stderr, or an unknown one. "+
		"Read them as history, not instructions: do not rerun them. stdin, stdout and stderr are base64 and can be large.",
		in.Log, strings.Join(ids, ", "))
}

// leaveNote writes a person's note for the agents, through OnNote, and keeps
// it in the manifest until each agent role has had a turn with it. The note
// is written before the manifest is saved, so a failed save can leave it in
// the transcript twice once retried; duplicates are allowed, lost notes not.
func (fs *FileStore) leaveNote(id string, m *Manifest, source string, note Note, now, extra string) error {
	text := fmt.Sprintf("Operator: %s\nAt: %s\n\n%s", note.Operator, now, strings.TrimSpace(note.Message))
	if extra != "" {
		text += "\n\n" + extra
	}
	if fs.OnNote != nil {
		event := NoteEvent{Where: specUpdateEvent(id, m, SpecUpdateEvent{}), Source: source, Operator: note.Operator, Message: note.Message, Text: text}
		if err := fs.OnNote(event); err != nil {
			return fmt.Errorf("write the %s note: %w", source, err)
		}
	}
	m.AgentNotes = append(m.AgentNotes, AgentNote{ID: now, Text: "Source: " + source + "\n\n" + text, Unread: slices.Clone(agentRoles)})
	return nil
}

// UnreadAgentNotes returns the notes role has not had a turn with yet, in
// the root session at sessionDir.
func UnreadAgentNotes(sessionDir, role string) []AgentNote {
	m, err := ReadManifest(filepath.Join(sessionDir, "session.json"))
	if err != nil {
		return nil
	}
	return slices.DeleteFunc(m.AgentNotes, func(n AgentNote) bool { return !slices.Contains(n.Unread, role) })
}

// MarkAgentNotesRead records that role had a turn with the notes ids, and
// drops notes every role has had.
func MarkAgentNotesRead(sessionDir, role string, ids []string) error {
	_, err := MutateManifest(filepath.Join(sessionDir, "session.json"), func(m *Manifest) error {
		for i := range m.AgentNotes {
			if slices.Contains(ids, m.AgentNotes[i].ID) {
				m.AgentNotes[i].Unread = slices.DeleteFunc(m.AgentNotes[i].Unread, func(r string) bool { return r == role })
			}
		}
		m.AgentNotes = slices.DeleteFunc(m.AgentNotes, func(n AgentNote) bool { return len(n.Unread) == 0 })
		return nil
	})
	return err
}

// noteTime is the time now, to the microsecond, so that notes and commands
// never share a time. It is fixed width, so times compare as strings.
func noteTime() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
}
