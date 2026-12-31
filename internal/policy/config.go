package policy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"github.com/consize-oss/consize/pkg/resource"
)

// SchemaVersion is the policy file schema understood by this build.
// EvaluatorVersion changes whenever the same inputs can produce a new result.
const (
	SchemaVersion    = 1
	EvaluatorVersion = "1.0.0"
	maxFileBytes     = 1 << 20
	maxPolicies      = 256
	maxRuleBytes     = 24 << 10
)

const (
	EffectAllow               = "allow"
	EffectDeny                = "deny"
	EffectRequireReview       = "require_review"
	EffectConstrain           = "constrain"
	EffectRequireVerification = "require_verification"
)

// Document is the on-disk policy set.
type Document struct {
	SchemaVersion int    `json:"schema_version"`
	Policies      []Rule `json:"policies"`
}

type Rule struct {
	ID          string            `json:"id"`
	Version     string            `json:"version"`
	Enabled     *bool             `json:"enabled"`
	Description string            `json:"description,omitempty"`
	Selectors   Selectors         `json:"selectors,omitempty"`
	Effect      string            `json:"effect"`
	Constraints *Constraints      `json:"constraints,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

// Selectors are conjunctive across fields and disjunctive within a field. An
// omitted field matches anything.
type Selectors struct {
	ResourceTypes       []string          `json:"resource_types,omitempty"`
	Providers           []string          `json:"providers,omitempty"`
	Environments        []string          `json:"environments,omitempty"`
	Owners              []string          `json:"owners,omitempty"`
	Criticalities       []string          `json:"criticalities,omitempty"`
	Labels              map[string]string `json:"labels,omitempty"`
	Risk                []string          `json:"risk,omitempty"`
	Confidence          []string          `json:"confidence,omitempty"`
	RecommendationTypes []string          `json:"recommendation_types,omitempty"`
	ActionModes         []string          `json:"action_modes,omitempty"`
}

type Constraints struct {
	// MaxReductionRatio is the largest allowed (current-proposed)/current for
	// either a request or a limit.
	MaxReductionRatio *float64 `json:"max_reduction_ratio,omitempty"`
	MinConfidence     string   `json:"min_confidence,omitempty"`
	AllowedModes      []string `json:"allowed_action_modes,omitempty"`
}

var (
	ruleID      = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	ruleVersion = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$`)
)

var (
	knownEnvironments  = []string{resource.EnvProduction, resource.EnvStaging, resource.EnvDevelopment}
	knownCriticalities = []string{resource.CriticalityLow, resource.CriticalityMedium, resource.CriticalityHigh}
	knownLevels        = []string{"low", "medium", "high"}
	knownModes         = []string{ModeDryRun, ModeApproved, ModeAuto}
)

// snapshot is an immutable, validated policy set.
type snapshot struct {
	rules  []Rule
	digest string
}

func load(path string) (*snapshot, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open policy file: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read policy file: %w", err)
	}
	return parse(data)
}

func parse(data []byte) (*snapshot, error) {
	if len(data) > maxFileBytes {
		return nil, errors.New("policy file exceeds 1 MiB")
	}
	if err := checkKeys(data); err != nil {
		return nil, fmt.Errorf("decode policy file: %w", err)
	}
	var doc Document
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode policy file: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("policy file must contain exactly one JSON object")
	}
	if doc.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("unsupported policy schema_version %d", doc.SchemaVersion)
	}
	if len(doc.Policies) == 0 || len(doc.Policies) > maxPolicies {
		return nil, fmt.Errorf("policy file must contain between 1 and %d policies", maxPolicies)
	}
	seen := map[string]bool{}
	for i := range doc.Policies {
		r := &doc.Policies[i]
		if err := r.validate(); err != nil {
			return nil, fmt.Errorf("policy %q: %w", r.ID, err)
		}
		if seen[r.ID] {
			return nil, fmt.Errorf("duplicate policy id %q", r.ID)
		}
		seen[r.ID] = true
		r.normalize()
		// Each rule must fit in one audit event so its contents are preserved.
		if raw, err := json.Marshal(r); err != nil || len(raw) > maxRuleBytes {
			return nil, fmt.Errorf("policy %q exceeds %d bytes", r.ID, maxRuleBytes)
		}
	}
	sort.Slice(doc.Policies, func(i, j int) bool { return doc.Policies[i].ID < doc.Policies[j].ID })
	for i, a := range doc.Policies {
		for _, b := range doc.Policies[i+1:] {
			contradictory := a.Effect == EffectAllow && b.Effect == EffectDeny || a.Effect == EffectDeny && b.Effect == EffectAllow
			if contradictory && *a.Enabled && *b.Enabled && reflect.DeepEqual(a.Selectors, b.Selectors) {
				return nil, fmt.Errorf("policies %q and %q allow and deny the same selectors", a.ID, b.ID)
			}
		}
	}
	// The digest covers the canonical form, so file and list ordering do not matter.
	canonical, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(canonical)
	return &snapshot{rules: doc.Policies, digest: "sha256:" + hex.EncodeToString(sum[:])}, nil
}

var schemaKeys = map[string]bool{}

func init() {
	for _, k := range []string{"schema_version", "policies", "id", "version", "enabled", "description", "selectors", "effect", "constraints", "metadata",
		"resource_types", "providers", "environments", "owners", "criticalities", "labels", "risk", "confidence", "recommendation_types", "action_modes",
		"max_reduction_ratio", "min_confidence", "allowed_action_modes"} {
		schemaKeys[k] = true
	}
}

// checkKeys rejects what encoding/json accepts silently: repeated keys, keys
// that differ from the schema only by case, and null values. Any of these can
// replace a restrictive setting without an error.
func checkKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var value func(free bool, depth int) error
	value = func(free bool, depth int) error {
		token, err := dec.Token()
		if err != nil {
			return err
		}
		if token == nil {
			return errors.New("null values are not allowed")
		}
		open, ok := token.(json.Delim)
		if !ok {
			return nil
		}
		if depth > 8 {
			return errors.New("policy file is nested too deeply")
		}
		seen := map[string]bool{}
		for dec.More() {
			childFree := false
			if open == '{' {
				token, err := dec.Token()
				if err != nil {
					return err
				}
				key, ok := token.(string)
				if !ok {
					return errors.New("object key must be a string")
				}
				if seen[key] {
					return fmt.Errorf("duplicate key %q", key)
				}
				seen[key] = true
				if !free && !schemaKeys[key] {
					return fmt.Errorf("unknown field %q", key)
				}
				childFree = !free && (key == "labels" || key == "metadata")
			}
			if err := value(childFree, depth+1); err != nil {
				return err
			}
		}
		_, err = dec.Token()
		return err
	}
	return value(false, 0)
}

func (r *Rule) validate() error {
	if !ruleID.MatchString(r.ID) || r.ID == FoundationPolicyID {
		return errors.New("id must be lowercase letters, digits, '.', '_' or '-' and not reserved")
	}
	if !ruleVersion.MatchString(r.Version) {
		return errors.New("version must be MAJOR.MINOR.PATCH")
	}
	if r.Enabled == nil {
		return errors.New("enabled is required")
	}
	switch r.Effect {
	case EffectAllow, EffectDeny, EffectRequireReview, EffectRequireVerification:
		if r.Constraints != nil {
			return fmt.Errorf("constraints are only valid with effect %q", EffectConstrain)
		}
	case EffectConstrain:
		c := r.Constraints
		if c == nil || c.MaxReductionRatio == nil && c.MinConfidence == "" && len(c.AllowedModes) == 0 {
			return errors.New("constrain requires at least one constraint")
		}
		if c.MaxReductionRatio != nil && (*c.MaxReductionRatio < 0 || *c.MaxReductionRatio > 1) {
			return errors.New("max_reduction_ratio must be between 0 and 1")
		}
		if c.MinConfidence != "" && !contains(knownLevels, c.MinConfidence) {
			return errors.New("min_confidence must be low, medium or high")
		}
		if err := within("allowed_action_modes", c.AllowedModes, knownModes); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unsupported effect %q", r.Effect)
	}
	s := r.Selectors
	for name, check := range map[string]struct{ got, allowed []string }{
		"environments":  {s.Environments, knownEnvironments},
		"criticalities": {s.Criticalities, knownCriticalities},
		"risk":          {s.Risk, knownLevels},
		"confidence":    {s.Confidence, knownLevels},
		"action_modes":  {s.ActionModes, knownModes},
	} {
		if err := within(name, check.got, check.allowed); err != nil {
			return err
		}
	}
	for name, values := range map[string][]string{"resource_types": s.ResourceTypes, "providers": s.Providers, "owners": s.Owners, "recommendation_types": s.RecommendationTypes} {
		if values != nil && len(values) == 0 {
			return fmt.Errorf("%s must be omitted or non-empty", name)
		}
		for _, v := range values {
			if strings.TrimSpace(v) == "" || v != strings.TrimSpace(v) || name == "owners" && strings.EqualFold(v, resource.OwnerUnassigned) {
				return fmt.Errorf("%s contains an invalid value", name)
			}
		}
	}
	if s.Labels != nil && len(s.Labels) == 0 {
		return errors.New("labels must be omitted or non-empty")
	}
	for k := range s.Labels {
		if strings.TrimSpace(k) == "" {
			return errors.New("label keys must not be empty")
		}
	}
	return nil
}

func (r *Rule) normalize() {
	s := &r.Selectors
	for _, list := range [][]string{s.ResourceTypes, s.Providers, s.Environments, s.Owners, s.Criticalities, s.Risk, s.Confidence, s.RecommendationTypes, s.ActionModes} {
		sort.Strings(list)
	}
	if r.Constraints != nil {
		sort.Strings(r.Constraints.AllowedModes)
	}
}

func within(name string, got, allowed []string) error {
	if got != nil && len(got) == 0 {
		return fmt.Errorf("%s must be omitted or non-empty", name)
	}
	for _, v := range got {
		if !contains(allowed, v) {
			return fmt.Errorf("%s: unknown value %q", name, v)
		}
	}
	return nil
}

func contains(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}
