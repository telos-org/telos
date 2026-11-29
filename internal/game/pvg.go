package game

import (
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/telos-org/telos/internal/evidence"
	"github.com/telos-org/telos/internal/spec"
)

const maxRecoverableAgentFailures = 3

// PVG runs the prover-verifier loop for one compiled environment.
type PVG struct {
	Compiled          *spec.CompiledEnvironment
	Executor          AgentExecutor
	State             *PVGState
	Config            PVGConfig
	Result            *PVGResult
	Evidence          *evidence.Evidence
	diagnosticLogPath string
	diagnosticError   string
}

// NewPVG creates a new PVG game instance.
func NewPVG(compiled *spec.CompiledEnvironment, executor AgentExecutor, state *PVGState, config PVGConfig) *PVG {
	ev := evidence.New(compiled.Environment.Name, state.EvidencePath, state.SessionID, config.EpochID)
	result := &PVGResult{SystemName: compiled.Environment.Name}
	result.EvidencePath = ev.Path
	result.TranscriptPath = state.TranscriptPath

	InitializeTranscript(state.TranscriptPath, state.SessionID,
		compiled.Environment.Name, ev.Path, ev.StartedAt)

	return &PVG{
		Compiled: compiled,
		Executor: executor,
		State:    state,
		Config:   config,
		Result:   result,
		Evidence: ev,
	}
}

// Run executes the full PVG loop.
func (p *PVG) Run() *PVGResult {
	p.Evidence.Log("game_start", 0, "system", nil)
	defer func() {
		p.checkpointWorkspace()
		p.Evidence.Close()
	}()

	result, err := p.runLoop()
	if err != nil {
		p.Result.Error = err.Error()
		p.logDiagnostic("system", p.Result.Error, "")
		p.Evidence.Log("game_error", p.Result.Rounds, "system", map[string]interface{}{
			"message":  "Runtime execution failed.",
			"log_path": p.diagnosticLogPath,
			"type":     "PVGError",
		})
		return p.end(GameFailure)
	}
	return result
}

func (p *PVG) runLoop() (*PVGResult, error) {
	if p.Config.Verbose {
		log.Printf("=== PVG START: %s ===", p.Compiled.Environment.Name)
	}

	return p.runDefaultLoop(), nil
}

func (p *PVG) runDefaultLoop() *PVGResult {
	// Failures count per role: one role's successes say nothing about the
	// other's failures, which would otherwise never reach the limit.
	proverFailures, verifierFailures := 0, 0
	reviewCyclesCompleted := 0
	deadline := p.runDeadline()

	for {
		if p.runDurationExhausted(deadline) {
			return p.failRunDurationExhausted()
		}
		if p.shouldStop(deadline) {
			return p.end(GameStopped)
		}
		turn := p.runProverTurn(deadline)
		if p.runDurationExhausted(deadline) {
			return p.failRunDurationExhausted()
		}
		if p.shouldStop(deadline) {
			return p.end(GameStopped)
		}
		if turn.Error != "" {
			if p.turnFailureExceeded(turn, &proverFailures) {
				return p.end(GameFailure)
			}
		} else {
			proverFailures = 0
		}
		if p.overBudget(p.Result.Rounds, "prover") {
			return p.end(GameFailure)
		}

		if p.runDurationExhausted(deadline) {
			return p.failRunDurationExhausted()
		}
		if p.shouldStop(deadline) {
			return p.end(GameStopped)
		}
		turn = p.runVerifierTurn(deadline)
		if p.runDurationExhausted(deadline) {
			return p.failRunDurationExhausted()
		}
		if p.shouldStop(deadline) {
			return p.end(GameStopped)
		}
		if turn.Error != "" {
			if p.turnFailureExceeded(turn, &verifierFailures) {
				return p.end(GameFailure)
			}
		} else {
			verifierFailures = 0
		}
		if p.verifierBlocked(turn) {
			return p.end(GameBlocked)
		}
		if turn.Error == "" && turn.Status == StatusConcede {
			p.Result.VerifierConceded = true
			if p.Config.Verbose {
				log.Printf("=== PVG SUCCESS: verifier conceded ===")
			}
			return p.end(GameSuccess)
		}
		if turn.Error == "" {
			reviewCyclesCompleted++
		}
		if p.reviewBudgetExhausted(reviewCyclesCompleted) {
			p.Result.Error = fmt.Sprintf("review_budget_exhausted: verifier did not concede within %d review cycles", p.Config.Until)
			p.Result.CompletionReason = "review_budget_exhausted"
			return p.end(GameFailure)
		}
		if p.overBudget(p.Result.Rounds, "verifier") {
			return p.end(GameFailure)
		}
	}
}

func (p *PVG) failRunDurationExhausted() *PVGResult {
	p.Result.Error = fmt.Sprintf("run_duration_exhausted: exceeded %d seconds", p.Config.UntilSeconds)
	p.Result.CompletionReason = "run_duration_exhausted"
	return p.end(GameFailure)
}

func (p *PVG) runDeadline() time.Time {
	if p.Config.UntilSeconds <= 0 {
		return time.Time{}
	}
	return time.Now().Add(time.Duration(p.Config.UntilSeconds) * time.Second)
}

func (p *PVG) runDurationExhausted(deadline time.Time) bool {
	return !deadline.IsZero() && time.Now().After(deadline)
}

func (p *PVG) runProverTurn(deadline time.Time) TurnResult {
	p.Result.Rounds++
	p.Result.ProverRounds++
	roundNum := p.Result.Rounds
	p.Evidence.Log("round_start", roundNum, "prover", map[string]interface{}{"audience": "user"})

	task := spec.RenderTask(spec.RoleProver, p.Compiled, p.State.TranscriptPath)
	return p.runTurnWithNotes(roundNum, "prover", p.Result.ProverRounds, task, deadline)
}

func (p *PVG) runVerifierTurn(deadline time.Time) TurnResult {
	p.Result.Rounds++
	p.Result.VerifierRounds++
	roundNum := p.Result.Rounds
	p.Evidence.Log("round_start", roundNum, "verifier", map[string]interface{}{"audience": "user"})

	task := spec.RenderTask(spec.RoleVerifier, p.Compiled, p.State.TranscriptPath)
	if p.Config.RecordBlock != nil {
		task = spec.RenderRootVerifierTask(p.Compiled, p.State.TranscriptPath)
	}
	return p.runTurnWithNotes(roundNum, "verifier", p.Result.VerifierRounds, task, deadline)
}

// runTurnWithNotes runs a turn whose task ends with the people's notes the
// role has not had yet. They count as read once a turn ends without an
// error, so a failed turn gets them again.
func (p *PVG) runTurnWithNotes(roundNum int, role string, roleRound int, task string, deadline time.Time) TurnResult {
	var notes []Note
	if p.Config.UnreadNotes != nil {
		notes = p.Config.UnreadNotes(role)
	}
	ids := make([]string, len(notes))
	if len(notes) > 0 {
		task += "\n\n# Notes from people\n\nA person paused or resumed your agents since your last turn. " +
			"These notes are also in the transcript.\n"
		for i, note := range notes {
			ids[i] = note.ID
			task += "\n<external_update>\n" + note.Text + "\n</external_update>\n"
		}
	}
	turn := p.runAgentTurn(roundNum, role, roleRound, task, deadline)
	if len(notes) > 0 && turn.Error == "" {
		if err := p.Config.NotesRead(role, ids); err != nil {
			log.Printf("record the notes %s read: %v", role, err)
		}
	}
	return turn
}

// verifierBlocked reports a root verifier's verdict that the spec cannot be
// satisfied. A block without a sentence for the spec author, or one that
// could not be recorded, counts as CONTINUE.
func (p *PVG) verifierBlocked(turn TurnResult) bool {
	if turn.Error != "" || turn.Status != StatusBlocked || p.Config.RecordBlock == nil {
		return false
	}
	message := ExtractBlockedMessage(turn.Logs)
	if message == "" {
		return false
	}
	reason := p.Config.RecordBlock(message)
	if reason == "" {
		return false
	}
	p.Result.BlockedMessage = message
	p.Evidence.Log("goal_blocked", p.Result.Rounds, "verifier", map[string]interface{}{
		"audience": "user",
		"reason":   reason,
		"message":  message,
	})
	return true
}

func (p *PVG) turnFailureExceeded(turn TurnResult, consecutive *int) bool {
	if !turn.Recoverable {
		p.Result.Error = turn.Error
		p.Result.ProviderError = providerError(turn)
		return true
	}
	*consecutive++
	if *consecutive <= maxRecoverableAgentFailures {
		// Logged only when the turn is retried: the failure past the budget
		// ends the game instead, and the game's end reports it.
		p.Evidence.Log("agent_failure_recoverable", p.Result.Rounds, turn.Role, map[string]interface{}{
			"message":              "Agent turn failed.",
			"log_path":             p.diagnosticLogPath,
			"consecutive_failures": *consecutive,
			"max_failures":         maxRecoverableAgentFailures,
		})
		return false
	}
	p.Result.Error = fmt.Sprintf("agent_failure_budget_exceeded: %s", turn.Error)
	p.Result.ProviderError = providerError(turn)
	return true
}

func providerError(turn TurnResult) string {
	if !turn.ProviderError {
		return ""
	}
	return turn.Error
}

func (p *PVG) shouldStop(deadline time.Time) bool {
	if p.runDurationExhausted(deadline) {
		return true
	}
	return p.Config.StopRequested != nil && p.Config.StopRequested()
}

func (p *PVG) runAgentTurn(roundNum int, role string, roleRound int, task string, deadline time.Time) TurnResult {
	ts := p.State.Turn(p.Config.EpochID, roundNum, role)
	ts.StopRequested = func() bool {
		return p.shouldStop(deadline)
	}
	turnID := fmt.Sprintf("%04d-%s", roundNum, role)
	recordedProgress := make(map[string]bool)
	ts.OnLiveEvent = func(event LiveAgentEvent) {
		if err := AppendLiveAgentEvent(p.State.TranscriptPath, role, roleRound, turnID, event); err != nil {
			return
		}
		if text := strings.TrimSpace(event.Text); event.Kind == "progress_update" && text != "" {
			recordedProgress[text] = true
		}
		p.Evidence.Log("agent_progress", roundNum, role, map[string]interface{}{
			"audience": "user",
			"kind":     event.Kind,
			"text":     event.Text,
			"turn_id":  turnID,
		})
	}
	var turn TurnResult
	if err := WriteTurnTask(ts, task); err != nil {
		turn = TurnResult{
			Role:   role,
			Status: StatusContinue,
			Logs:   fmt.Sprintf("turn_prepare_failed:%v", err),
			Error:  fmt.Sprintf("turn_prepare_failed:%v", err),
		}
	} else {
		turn = p.Executor.ExecuteTurn(task, role, ts)
	}
	if turn.Error == "" && p.Config.OnTurnSucceeded != nil {
		p.Config.OnTurnSucceeded()
	}
	p.Result.Accumulate(turn.Stats)
	logPath := ""
	if turn.Error != "" {
		logPath = p.logDiagnostic(role, turn.Error, turn.Logs)
	}
	p.Evidence.LogAgent(roundNum, role, string(turn.Status), &turn.Stats)

	AppendTurnWithOptions(p.State.TranscriptPath, role, roleRound, string(turn.Status),
		turn.Logs, &turn.Stats, turnID, turn.Error,
		AppendTurnOptions{
			IncludeStatus:    true,
			RunnerLogPath:    logPath,
			EpochID:          p.Config.EpochID,
			RecordedProgress: recordedProgress,
		})

	return turn
}

func (p *PVG) end(result GameResult) *PVGResult {
	p.Result.GameResult = result
	if p.Result.CompletionReason == "" {
		p.Result.CompletionReason = p.completionReason(result)
	}
	logPath := ""
	if p.Result.Error != "" {
		if p.diagnosticLogPath == "" || p.diagnosticError != p.Result.Error {
			p.logDiagnostic("system", p.Result.Error, "")
		}
		logPath = p.diagnosticLogPath
	}
	p.Evidence.LogGameEnd(string(result), p.Result.Rounds,
		p.Result.ProverRounds, p.Result.VerifierRounds,
		p.Result.VerifierConceded, p.Result.TotalCostUSD,
		p.Result.TotalInputTokens, p.Result.TotalOutputTokens,
		p.Result.TotalCacheReadTokens, p.Result.TotalCacheCreateTokens,
		logPath, p.Result.CompletionReason)

	AppendGameResult(p.State.TranscriptPath, string(result), logPath)
	return p.Result
}

func (p *PVG) logDiagnostic(role, failure, output string) string {
	p.diagnosticLogPath = ""
	p.diagnosticError = ""
	message := failure
	if output != "" && output != failure {
		message += "\n\nCaptured output:\n" + output
	}
	f, err := os.OpenFile(p.State.RunnerLogPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		log.Printf("write runner diagnostics: %v; turn failure: %s", err, message)
		return ""
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "\n[%s] session=%s epoch=%d turn=%04d-%s\n%s\n",
		time.Now().UTC().Format(time.RFC3339), p.State.SessionID, p.Config.EpochID, p.Result.Rounds, role, message)
	if err != nil {
		log.Printf("write runner diagnostics: %v; turn failure: %s", err, message)
		return ""
	}
	p.diagnosticLogPath = p.State.RunnerLogPath
	p.diagnosticError = failure
	return p.diagnosticLogPath
}

func (p *PVG) completionReason(result GameResult) string {
	switch result {
	case GameSuccess:
		if p.Result.VerifierConceded {
			return "verifier_conceded"
		}
		return "success"
	case GameStopped:
		return "stopped"
	case GameBlocked:
		return "blocked"
	default:
		return "failure"
	}
}

func (p *PVG) reviewBudgetExhausted(completed int) bool {
	return p.Config.Until > 0 && completed >= p.Config.Until && !p.Result.VerifierConceded
}

func (p *PVG) checkpointWorkspace() {
	dest := p.State.WorkspacePath
	if p.Executor.CheckpointWorkspace(dest) {
		p.Result.WorkspaceCheckpointPath = dest
		p.Evidence.LogWorkspaceCheckpoint(p.Result.Rounds, dest)
	}
}

func (p *PVG) overBudget(roundNum int, role string) bool {
	if p.Config.MaxCostUSD == nil {
		return false
	}
	cap := *p.Config.MaxCostUSD
	if p.Result.TotalCostUSD < cap {
		return false
	}
	p.Evidence.Log("budget_exceeded", roundNum, role, map[string]interface{}{
		"session_cost_usd": p.Result.TotalCostUSD,
		"cap_usd":          cap,
	})
	p.Result.Error = fmt.Sprintf("budget exceeded: $%.2f >= cap $%.2f",
		p.Result.TotalCostUSD, cap)
	return true
}
