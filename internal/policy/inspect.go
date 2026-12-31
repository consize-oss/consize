package policy

import (
	"encoding/json"
	"errors"
	"io/fs"
)

// Summary describes the active policy set.
type Summary struct {
	Source           string `json:"source"`
	PolicyID         string `json:"policy_id"`
	ConfigDigest     string `json:"config_digest"`
	EvaluatorVersion string `json:"evaluator_version"`
	Rules            []Rule `json:"rules"`
}

// Sources of the active policy.
const (
	SourceBuiltin = "builtin"
	SourceFile    = "file"
)

// Active returns a copy of what evaluation currently enforces.
func (e *Engine) Active() Summary {
	s := e.active.Load()
	if s == nil {
		digest := "builtin:" + FoundationPolicyID
		if e.AutoApplyNonProduction {
			digest += "+auto-non-production"
		}
		return Summary{Source: SourceBuiltin, PolicyID: FoundationPolicyID, ConfigDigest: digest, EvaluatorVersion: EvaluatorVersion, Rules: []Rule{}}
	}
	out := Summary{Source: SourceFile, PolicyID: FilePolicyID, ConfigDigest: s.digest, EvaluatorVersion: EvaluatorVersion, Rules: []Rule{}}
	// Rules hold pointers and maps, so hand out a deep copy.
	if data, err := json.Marshal(s.rules); err == nil {
		_ = json.Unmarshal(data, &out.Rules)
	}
	return out
}

// Check validates a proposed policy document without activating it.
func Check(data []byte) (string, []Rule, error) {
	s, err := parse(data)
	if err != nil {
		return "", nil, err
	}
	return s.digest, s.rules, nil
}

// PublicError describes a load failure without naming local files.
func PublicError(err error) string {
	var path *fs.PathError
	if errors.As(err, &path) {
		return "the policy file could not be read"
	}
	return err.Error()
}
