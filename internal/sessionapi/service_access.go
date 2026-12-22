package sessionapi

import "fmt"

// Who may open a goal's service.
const (
	ServicePrivate = "private"
	ServicePublic  = "public"
)

func validServiceAccess(access string) bool {
	return access == ServicePrivate || access == ServicePublic
}

// serviceAccessChanged reports whether going from one access to another is a
// switch: the agents hear about it and earlier checks no longer apply. The
// first access a goal gets is no switch: the agents read it with their task.
func serviceAccessChanged(from, to string) bool {
	return from != "" && from != to
}

// setServiceAccess records who may open the goal's service. On a switch the
// verifier's block, judged against the old access, may no longer hold, so it
// clears; a pause stays. The agents are told, so they check the spec against
// it again: the reconciler wakes them after every spec request, even one that
// leaves the spec as is.
func (fs *FileStore) setServiceAccess(id string, m *Manifest, access string) error {
	switched := serviceAccessChanged(m.ServiceAccess, access)
	m.ServiceAccess = access
	if !switched {
		return nil
	}
	if m.Issue.Blocked() {
		m.Issue = nil
	}
	text := fmt.Sprintf("A person made this goal's service %s at %s.", access, noteTime())
	return fs.writeNote(id, m, NoteEvent{Source: "settings", Text: text})
}
