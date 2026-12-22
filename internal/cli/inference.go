package cli

import (
	"github.com/telos-org/telos/internal/executor"
	"github.com/telos-org/telos/internal/game"
	"github.com/telos-org/telos/internal/sessionapi"
)

// sessionInferenceExecutor starts each prover/verifier turn with the
// session's current model, thinking, model definition, and connection, and
// tells the agents whether the goal's service is private or public. A child
// takes the root's settings once they are newer than the ones it inherited.
type sessionInferenceExecutor struct {
	*executor.PiExecutor
	sessionDir string
}

func (e *sessionInferenceExecutor) ExecuteTurn(task, role string, ts *game.TurnState) game.TurnResult {
	path := manifestPath(e.sessionDir)
	m, err := sessionapi.ReadManifest(path)
	root, _ := sessionapi.ReadRootManifest(e.sessionDir)
	if err == nil {
		if root != nil && root.Config.InferenceGeneration > m.Config.InferenceGeneration {
			m, err = sessionapi.MutateManifest(path, func(m *sessionapi.Manifest) error {
				m.Config.InferenceGeneration, m.Config.Model, m.Config.Thinking = root.Config.InferenceGeneration, root.Config.Model, root.Config.Thinking
				m.InferenceModelDefinition, m.InferenceConnection = root.InferenceModelDefinition, root.InferenceConnection
				return nil
			})
		}
	}
	if err != nil {
		return game.TurnResult{Role: role, Error: "read inference settings: " + err.Error()}
	}
	if m.Config.Model != "" {
		e.Model = m.Config.Model
	}
	if m.Config.Thinking != "" {
		e.Thinking = m.Config.Thinking
	}
	e.ModelDefinition, e.Connection = m.InferenceModelDefinition, m.InferenceConnection
	if root != nil {
		task += serviceAccessNotes[root.ServiceAccess]
	}
	return e.PiExecutor.ExecuteTurn(task, role, ts)
}

// serviceAccessNotes close the task with who may open the goal's service.
var serviceAccessNotes = map[string]string{
	sessionapi.ServicePrivate: "\n\n## Service access\n\nThis goal's service is private: Telos signs every visitor in and names them in the `Telos-User` header.\n",
	sessionapi.ServicePublic:  "\n\n## Service access\n\nThis goal's service is public: visitors are not signed in and carry no `Telos-User` header. Rules that give roles different permissions cannot apply; if the spec has them, the goal is blocked until it is private again.\n",
}
