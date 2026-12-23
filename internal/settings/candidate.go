package settings

import (
	"context"

	"agentcomputer/internal/config"
)

// candidateUnits are the plan groups whose apply validates the merged target
// against the execution runtime; a target that fails there can never apply,
// so it is refused before confirmation or persistence instead.
var candidateUnits = []string{"restricted_policy", "execution_specs"}

// validateCandidate runs the runtime's candidate check for plans that would
// apply the shared restricted defaults. A rejection is returned as a
// field-level problem naming the offending list; other errors pass through.
func (s *Service) validateCandidate(ctx context.Context, candidate *config.Config, plan Plan) error {
	validator, ok := s.runtime.(CandidateValidator)
	if !ok || !touchesCandidateUnits(plan) {
		return nil
	}
	if err := validator.ValidateCandidate(ctx, candidate.Clone()); err != nil {
		return candidateProblem(err, candidate)
	}
	return nil
}

func touchesCandidateUnits(plan Plan) bool {
	for _, group := range plan.Groups {
		for _, unit := range group.Units {
			for _, key := range candidateUnits {
				if unit == key {
					return true
				}
			}
		}
	}
	return false
}

func candidateProblem(err error, candidate *config.Config) error {
	reason, details, message, ok := rejectionOf(err)
	if !ok {
		return safeIfError(err)
	}
	return &Error{Status: 422, Type: "invalid_filesystem", Message: message, Field: mountField(candidate, details["path"]), Reason: reason, Details: details}
}

// mountField maps a rejected mount path back to the settings list that holds
// it, so the console can anchor the error on that field.
func mountField(candidate *config.Config, path string) string {
	lists := []struct {
		field string
		paths []string
	}{
		{"restricted_execution.readonly_paths", candidate.RestrictedExecution.ReadonlyPaths},
		{"restricted_execution.writable_paths", candidate.RestrictedExecution.WritablePaths},
		{"restricted_execution.hidden_paths", candidate.RestrictedExecution.HiddenPaths},
	}
	for _, list := range lists {
		for _, p := range list.paths {
			if p == path {
				return list.field
			}
		}
	}
	if path == "" {
		for _, list := range lists {
			if len(list.paths) > 256 {
				return list.field
			}
		}
	}
	return ""
}
