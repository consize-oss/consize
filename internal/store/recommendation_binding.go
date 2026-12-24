package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/consize-oss/consize/pkg/resource"
)

// RecommendationResourceFingerprint excludes registry clocks but binds the
// provider incarnation/version, configuration, metadata and lifecycle state.
func RecommendationResourceFingerprint(r resource.Resource) (string, error) {
	b, err := json.Marshal(struct {
		ID, Provider, Account, Region, Type, NativeID, Environment, Criticality, Lifecycle, Owner, Source string
		State, Metadata                                                                                   map[string]any
		Labels                                                                                            map[string]string
	}{r.ID, r.Provider, r.Account, r.Region, r.Type, r.ProviderResourceID, r.Environment, r.Criticality, r.LifecycleState, r.Owner, r.SourcePluginID, r.CurrentState, r.Metadata, r.Labels})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

type recommendationBinding struct{ Version, ResourceFingerprint, InputFingerprint, Scope string }

func bindingOf(rec Recommendation) (*recommendationBinding, error) {
	raw, ok := rec.Parameters["headroom"]
	if !ok {
		return nil, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var v struct {
		Version  string `json:"version"`
		Resource string `json:"resource_fingerprint"`
		Input    string `json:"input_fingerprint"`
		Scope    string `json:"scope"`
	}
	if err = json.Unmarshal(b, &v); err != nil {
		return nil, err
	}
	if len(v.Resource) != 64 || len(v.Input) != 64 || v.Scope == "" || len(v.Scope) > 512 || v.Version == "" || len(v.Version) > 64 {
		return nil, errors.New("invalid recommendation input binding")
	}
	if _, err = hex.DecodeString(v.Resource); err != nil {
		return nil, errors.New("invalid resource fingerprint")
	}
	if _, err = hex.DecodeString(v.Input); err != nil {
		return nil, errors.New("invalid input fingerprint")
	}
	return &recommendationBinding{v.Version, v.Resource, v.Input, v.Scope}, nil
}

// ValidateRecommendationResource rejects stale bound proposals before planning.
// Legacy/plugin proposals without the optional binding retain their contract.
func ValidateRecommendationResource(rec Recommendation, r resource.Resource) error {
	binding, err := bindingOf(rec)
	if err != nil {
		return err
	}
	if binding == nil {
		return nil
	}
	current, err := RecommendationResourceFingerprint(r)
	if err != nil {
		return err
	}
	if current != binding.ResourceFingerprint {
		return resource.ErrStaleObservation
	}
	return nil
}

func boundRecommendationMatch(rec, prior Recommendation, now time.Time) (duplicate, replacement bool, err error) {
	if prior.ResourceID != rec.ResourceID || prior.AlgorithmID != rec.AlgorithmID || !ValidRecommendationTransition(prior.Status, RecommendationSuperseded) {
		return false, false, nil
	}
	binding, err := bindingOf(rec)
	if err != nil || binding == nil {
		return false, false, err
	}
	if prior.ResourceID != rec.ResourceID || prior.AlgorithmID != rec.AlgorithmID {
		return false, false, nil
	}
	previous, err := bindingOf(prior)
	if err != nil {
		return false, false, err
	}
	if previous == nil || prior.ResourceID != rec.ResourceID || prior.AlgorithmID != rec.AlgorithmID || previous.Scope != binding.Scope || !ValidRecommendationTransition(prior.Status, RecommendationSuperseded) {
		return false, false, nil
	}
	if !prior.ExpiresAt.IsZero() && !prior.ExpiresAt.After(now) {
		return false, true, nil
	}
	return previous.InputFingerprint == binding.InputFingerprint, true, nil
}
