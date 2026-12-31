package verification

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
)

// Baseline rejection codes.
const (
	RejectIdentity   = "identity_mismatch"
	RejectChronology = "chronology_invalid"
	RejectStale      = "baseline_stale"
	RejectSignals    = "required_signal_unusable"
	RejectQuality    = "evidence_quality_blocked"
	RejectResource   = "resource_changed"
	RejectAmbiguous  = "mapping_ambiguous"
)

// DefaultDriftTolerance is the relative change in a baseline value above which
// a refreshed baseline is considered materially different.
const DefaultDriftTolerance = 0.20

// Baseline is the qualified pre-action reference. It records enough to show
// why the comparison was trusted and survives restarts because it is plain
// data.
type Baseline struct {
	ResourceID      string             `json:"resource_id"`
	PluginID        string             `json:"plugin_id"`
	CollectedAt     time.Time          `json:"collected_at"`
	Window          string             `json:"window"`
	ResourceVersion string             `json:"resource_version"`
	Replicas        int32              `json:"replicas"`
	Containers      []string           `json:"containers"`
	Values          map[string]float64 `json:"values"`
	Coverage        map[string]float64 `json:"coverage,omitempty"`
	Units           map[string]string  `json:"units,omitempty"`
	QualityState    string             `json:"quality_state"`
	Digest          string             `json:"digest"`
}

// BaselineInput is what the caller knows about the pre-action resource.
type BaselineInput struct {
	Snapshot plugin.MetricsSnapshot
	// ResourceID and PluginID are the identities the plan is bound to.
	ResourceID string
	PluginID   string
	// ResourceVersion is the version the baseline is claimed to represent and
	// CurrentResourceVersion is the live version at qualification time.
	ResourceVersion        string
	CurrentResourceVersion string
	Replicas               int32
	Containers             []string
	Now                    time.Time
}

// Rejection explains why a baseline cannot be trusted.
type Rejection struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// QualifyBaseline decides whether the snapshot can serve as the pre-action
// reference. Any rejection means the plan must not be created from it.
func (s *Service) QualifyBaseline(in BaselineInput, rules RuleSet) (Baseline, []Rejection) {
	var rejections []Rejection
	reject := func(code, format string, args ...any) {
		rejections = append(rejections, Rejection{Code: code, Message: fmt.Sprintf(format, args...)})
	}
	snap := in.Snapshot
	if snap.ResourceID != in.ResourceID || snap.PluginID != in.PluginID || in.ResourceID == "" {
		reject(RejectIdentity, "baseline evidence is for %q from %q, not the planned resource %q from %q", snap.ResourceID, snap.PluginID, in.ResourceID, in.PluginID)
	}
	for _, record := range snap.Records {
		if record.ResourceID != snap.ResourceID || record.PluginID != snap.PluginID {
			reject(RejectAmbiguous, "evidence record %q maps to a different resource or plugin than the snapshot", record.Signal)
			break
		}
	}
	switch {
	case snap.CollectedAt.IsZero() || snap.CollectedAt.After(in.Now):
		reject(RejectChronology, "baseline was collected at an invalid time")
	case in.Now.Sub(snap.CollectedAt) > rules.Schedule.MaxBaselineAge:
		reject(RejectStale, "baseline is %s old; the limit is %s", in.Now.Sub(snap.CollectedAt).Round(time.Second), rules.Schedule.MaxBaselineAge)
	}
	if in.CurrentResourceVersion != in.ResourceVersion {
		reject(RejectResource, "the resource changed after the baseline was collected, so it no longer represents the pre-action state")
	}
	values := map[string]float64{}
	for _, key := range requiredKeys(rules) {
		v, ok := numericSignal(snap, key)
		if !ok || !finite(v) || v < 0 {
			reject(RejectSignals, "required baseline signal %q is missing or not a usable number", key)
			continue
		}
		values[key] = v
	}
	assessment := s.AssessQuality(snap, in.Now)
	for _, dimension := range assessment.Dimensions {
		if dimension.Mandatory && dimension.Status != "pass" {
			reject(RejectQuality, "%s: %s: %s", dimension.Signal, dimension.Code, dimension.Message)
		}
	}
	coverage := map[string]float64{}
	for key, c := range snap.Coverage {
		if c.ExpectedPoints > 0 {
			coverage[key] = float64(c.ActualPoints) / float64(c.ExpectedPoints)
		}
	}
	units := map[string]string{}
	for _, record := range snap.Records {
		if record.Unit != "" {
			units[record.Signal] = record.Unit
		}
	}
	baseline := Baseline{
		ResourceID:      snap.ResourceID,
		PluginID:        snap.PluginID,
		CollectedAt:     snap.CollectedAt.UTC(),
		Window:          snap.Window,
		ResourceVersion: in.ResourceVersion,
		Replicas:        in.Replicas,
		Containers:      sortedCopy(in.Containers),
		Values:          values,
		Coverage:        coverage,
		Units:           units,
		QualityState:    assessment.State,
	}
	baseline.Digest = digestOf(baseline)
	return baseline, rejections
}

// Drift describes how a refreshed baseline differs from the one a plan used.
type Drift struct {
	Material bool     `json:"material"`
	Changes  []string `json:"changes"`
	// InvalidatesRecommendation is set when the pre-action resource no longer
	// looks like the one the recommendation was made for. The recommendation
	// and its policy review must be renewed before the action proceeds.
	InvalidatesRecommendation bool `json:"invalidates_recommendation"`
}

// CompareBaselines reports whether fresh evidence materially differs from the
// baseline of an existing plan. A relative change above tolerance in any
// value, or a change in replicas or containers, is material.
func CompareBaselines(previous, fresh Baseline, tolerance float64) Drift {
	if !finite(tolerance) || tolerance <= 0 {
		tolerance = DefaultDriftTolerance
	}
	var d Drift
	if previous.ResourceID != fresh.ResourceID || previous.PluginID != fresh.PluginID {
		d.Changes = append(d.Changes, "baseline identity changed")
	}
	if previous.ResourceVersion != fresh.ResourceVersion {
		d.Changes = append(d.Changes, "resource version changed")
	}
	if previous.Replicas != fresh.Replicas {
		d.Changes = append(d.Changes, fmt.Sprintf("replicas changed from %d to %d", previous.Replicas, fresh.Replicas))
	}
	if fmt.Sprint(previous.Containers) != fmt.Sprint(fresh.Containers) {
		d.Changes = append(d.Changes, "container set changed")
	}
	keys := make([]string, 0, len(previous.Values))
	for key := range previous.Values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		old := previous.Values[key]
		now, ok := fresh.Values[key]
		switch {
		case !ok:
			d.Changes = append(d.Changes, fmt.Sprintf("%s is no longer available", key))
		case old == 0 && now != 0, old != 0 && math.Abs(now-old)/math.Abs(old) > tolerance:
			d.Changes = append(d.Changes, fmt.Sprintf("%s changed from %.6g to %.6g", key, old, now))
		}
	}
	d.Material = len(d.Changes) > 0
	d.InvalidatesRecommendation = d.Material
	return d
}

func requiredKeys(r RuleSet) []string {
	keys := []string{"memory_working_set_bytes_p95", "cpu_cores_p95", "restarts_30m_max"}
	seen := map[string]bool{}
	for _, key := range keys {
		seen[key] = true
	}
	for _, rule := range r.Signals {
		key := rule.Signal + "_" + rule.Statistic
		if !seen[key] {
			keys = append(keys, key)
			seen[key] = true
		}
	}
	return keys
}

func sortedCopy(in []string) []string {
	out := append([]string{}, in...)
	sort.Strings(out)
	return out
}

func digestOf(v any) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
