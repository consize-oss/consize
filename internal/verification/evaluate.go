package verification

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/consize-oss/consize/pkg/plugin"
)

// WorkloadObservation is the live availability and rollout state of the
// verified workload, read from the provider rather than inferred from metrics.
type WorkloadObservation struct {
	ObservedAt         time.Time `json:"observed_at"`
	Generation         int64     `json:"generation"`
	ObservedGeneration int64     `json:"observed_generation"`
	DesiredReplicas    int32     `json:"desired_replicas"`
	UpdatedReplicas    int32     `json:"updated_replicas"`
	ReadyReplicas      int32     `json:"ready_replicas"`
	AvailableReplicas  int32     `json:"available_replicas"`
}

// Observation is the post-action evidence for one evaluation of a plan.
type Observation struct {
	After       plugin.MetricsSnapshot
	Workload    *WorkloadObservation
	WindowStart time.Time
	WindowEnd   time.Time
	Now         time.Time
}

// Evaluate applies the plan's rules to the observation. It is deterministic:
// the same plan, observation and clock value always give the same result.
func (s *Service) Evaluate(plan Plan, obs Observation) Evaluation {
	ev := Evaluation{
		ModelVersion:   ModelVersion,
		PlanDigest:     plan.Digest,
		RuleSetVersion: plan.RuleSet.Version,
		WindowStart:    obs.WindowStart.UTC(),
		WindowEnd:      obs.WindowEnd.UTC(),
		EvaluatedAt:    obs.Now.UTC(),
		Checks:         []CheckResult{},
		Reasons:        []string{},
	}
	if err := plan.Verify(); err != nil {
		ev.Outcome = OutcomeInconclusive
		ev.Reasons = []string{"plan integrity: " + err.Error()}
		ev.Rollback = RollbackAssessment{Reason: "the plan failed its integrity check, so no conclusion about the workload can be drawn"}
		ev.Statement = statement(ev)
		return ev
	}
	rules := plan.RuleSet
	quality, g := s.qualityCheck(plan, obs)
	ev.Checks = append(ev.Checks, quality)
	ev.Checks = append(ev.Checks, increaseCheck(plan, obs, g, CheckMemoryP95, "memory_working_set_bytes_p95", rules.Memory))
	ev.Checks = append(ev.Checks, increaseCheck(plan, obs, g, CheckCPUP95, "cpu_cores_p95", rules.CPU))
	ev.Checks = append(ev.Checks, restartCheck(plan, obs, g))
	if rules.Availability.Enabled {
		ev.Checks = append(ev.Checks, availabilityCheck(plan, obs))
	}
	for _, rule := range rules.Signals {
		ev.Checks = append(ev.Checks, signalCheck(plan, obs, g, rule))
	}
	for i := range ev.Checks {
		applySeverity(&ev.Checks[i])
	}
	aggregate(&ev, rules)
	ev.Statement = statement(ev)
	return ev
}

// gate records which evidence cannot be trusted. A global block (wrong
// resource, wrong units, bad chronology) rejects every metric comparison; a
// per-signal block rejects only the checks that use that signal.
type gate struct {
	global  bool
	code    string
	why     string
	blocked map[string]string
}

// globalBlock applies before a signal is even read.
func (g gate) globalBlock() (code, why string, blocked bool) { return g.code, g.why, g.global }

// signalBlock applies to a signal that is present but untrustworthy. Absence
// and unusable values are reported first by observed, with their own codes.
func (g gate) signalBlock(key string) (code, why string, blocked bool) {
	if code, ok := g.blocked[key]; ok {
		return ReasonQualityBlocked, fmt.Sprintf("evidence for %s does not meet the quality gates (%s), so it cannot be compared", key, code), true
	}
	return "", "", false
}

// qualityCheck covers identity, chronology, units and evidence quality. Quality
// is always mandatory: a comparison of untrustworthy evidence is not a result.
// Quality problems on signals that only feed advisory checks do not block; they
// make those advisory checks warn instead.
func (s *Service) qualityCheck(plan Plan, obs Observation) (CheckResult, gate) {
	c := CheckResult{ID: "evidence_quality", Kind: CheckEvidenceQuality, Severity: SeverityMandatory}
	after := obs.After
	globalBlock := func(code, why string) (CheckResult, gate) {
		return inconclusive(c, code, why), gate{global: true, code: code, why: why}
	}
	switch {
	case after.ResourceID != plan.ResourceID || after.PluginID != plan.MetricsPluginID:
		return globalBlock(ReasonIdentityMismatch, fmt.Sprintf("post-action evidence is for %q from %q, not the planned resource %q from %q", after.ResourceID, after.PluginID, plan.ResourceID, plan.MetricsPluginID))
	case after.CollectedAt.Before(plan.Baseline.CollectedAt) || after.CollectedAt.Before(obs.WindowStart) || after.CollectedAt.After(obs.Now):
		return globalBlock(ReasonIdentityMismatch, "post-action evidence was collected outside the verification window")
	}
	for _, record := range after.Records {
		if record.ResourceID != after.ResourceID || record.PluginID != after.PluginID {
			return globalBlock(ReasonIdentityMismatch, fmt.Sprintf("evidence record %q maps to a different resource or plugin than the snapshot", record.Signal))
		}
	}
	for _, record := range after.Records {
		if before, ok := plan.Baseline.Units[record.Signal]; ok && record.Unit != "" && before != record.Unit {
			return globalBlock(ReasonUnitMismatch, fmt.Sprintf("%s is measured in %q after the action but %q in the baseline", record.Signal, record.Unit, before))
		}
	}
	if want := plan.QueryVersions; len(want) > 0 {
		got := QueryVersions(after)
		for signal, version := range want {
			if now, ok := got[signal]; ok && now != version {
				return globalBlock(ReasonQueryChanged, fmt.Sprintf("%s was collected with a different query than the one the plan was sealed with", signal))
			}
		}
	}
	assessment := s.AssessQuality(after, obs.Now)
	c.Quality = assessment.State
	g := gate{blocked: map[string]string{}}
	severities := signalSeverities(plan.RuleSet)
	var mandatoryBlocked []string
	for _, dimension := range assessment.Dimensions {
		if !dimension.Mandatory || dimension.Status == "pass" {
			continue
		}
		g.blocked[dimension.Signal] = dimension.Code
		if severity, known := severities[dimension.Signal]; !known || severity == SeverityMandatory {
			mandatoryBlocked = append(mandatoryBlocked, dimension.Signal+": "+dimension.Code)
		}
	}
	if len(mandatoryBlocked) > 0 {
		return inconclusive(c, ReasonQualityBlocked, "post-action evidence does not meet the quality gates ("+strings.Join(mandatoryBlocked, "; ")+")"), g
	}
	c.Status, c.ReasonCode, c.Explanation = CheckPass, ReasonWithinLimits, "post-action evidence is for the planned resource, in matching units, and meets the quality gates"
	return c, g
}

// signalSeverities maps each compared signal key to the severity of the check
// that depends on it.
func signalSeverities(r RuleSet) map[string]Severity {
	m := map[string]Severity{
		"memory_working_set_bytes_p95": r.Memory.Severity,
		"cpu_cores_p95":                r.CPU.Severity,
		"restarts_30m_max":             r.Restarts.Severity,
	}
	for _, rule := range r.Signals {
		m[rule.Signal+"_"+rule.Statistic] = rule.Severity
	}
	return m
}

func increaseCheck(plan Plan, obs Observation, g gate, kind CheckKind, key string, limit IncreaseLimit) CheckResult {
	c := CheckResult{ID: string(kind), Kind: kind, Severity: limit.Severity, Signal: strings.TrimSuffix(key, "_p95"), Statistic: "p95", Unit: plan.Baseline.Units[key]}
	b, ok := plan.Baseline.Values[key]
	if !ok {
		return inconclusive(c, ReasonBaselineRejected, "the plan has no baseline value for "+key)
	}
	c.Baseline = &b
	a, status, code, why := observed(obs.After, key)
	if blockedCode, blockedWhy, blocked := g.globalBlock(); blocked {
		return inconclusive(c, blockedCode, blockedWhy)
	}
	if status != "" {
		c.Status, c.ReasonCode, c.Explanation = status, code, why
		return c
	}
	if blockedCode, blockedWhy, blocked := g.signalBlock(key); blocked {
		return inconclusive(c, blockedCode, blockedWhy)
	}
	c.Observed = &a
	ratio := Limit{Type: "ratio", Value: limit.MaxRatio}
	if b <= 0 {
		ratio.Exceeded = a > 0
	} else {
		ratio.Exceeded = a/b > limit.MaxRatio
	}
	c.Limits = []Limit{ratio}
	increase := Limit{}
	if limit.MaxIncrease != nil {
		increase = Limit{Type: "absolute_increase", Value: *limit.MaxIncrease, Exceeded: a-b > *limit.MaxIncrease}
		c.Limits = append(c.Limits, increase)
	}
	switch {
	case ratio.Exceeded:
		c.Status, c.ReasonCode = CheckFail, ReasonRatioExceeded
		c.Explanation = fmt.Sprintf("%s rose from %.6g to %.6g, above the %.4gx limit", key, b, a, limit.MaxRatio)
	case increase.Exceeded:
		c.Status, c.ReasonCode = CheckFail, ReasonIncreaseExceeded
		c.Explanation = fmt.Sprintf("%s rose by %.6g, above the %.6g limit", key, a-b, increase.Value)
	default:
		c.Status, c.ReasonCode = CheckPass, ReasonWithinLimits
		c.Explanation = fmt.Sprintf("%s moved from %.6g to %.6g, within its limits", key, b, a)
	}
	return c
}

func restartCheck(plan Plan, obs Observation, g gate) CheckResult {
	const key = "restarts_30m_max"
	rule := plan.RuleSet.Restarts
	c := CheckResult{ID: string(CheckRestarts), Kind: CheckRestarts, Severity: rule.Severity, Signal: "restarts_30m", Statistic: "max", Unit: plan.Baseline.Units[key]}
	if b, ok := plan.Baseline.Values[key]; ok {
		c.Baseline = &b
	}
	a, status, code, why := observed(obs.After, key)
	if blockedCode, blockedWhy, blocked := g.globalBlock(); blocked {
		return inconclusive(c, blockedCode, blockedWhy)
	}
	if status != "" {
		c.Status, c.ReasonCode, c.Explanation = status, code, why
		return c
	}
	if blockedCode, blockedWhy, blocked := g.signalBlock(key); blocked {
		return inconclusive(c, blockedCode, blockedWhy)
	}
	// The restart count over the isolated window is compared with the limit
	// directly. Comparing with the baseline would let earlier restarts mask new
	// ones. Counter resets are handled by the rate query, so a negative value
	// is rejected as invalid above rather than treated as zero.
	c.Observed = &a
	c.Limits = []Limit{{Type: "max_restarts", Value: rule.MaxDelta, Exceeded: a > rule.MaxDelta}}
	if a > rule.MaxDelta {
		c.Status, c.ReasonCode = CheckFail, ReasonRestartsExceeded
		c.Explanation = fmt.Sprintf("%.6g container restarts in the window, above the limit of %.6g", a, rule.MaxDelta)
		return c
	}
	c.Status, c.ReasonCode, c.Explanation = CheckPass, ReasonWithinLimits, fmt.Sprintf("%.6g container restarts in the window, within the limit of %.6g", a, rule.MaxDelta)
	return c
}

func availabilityCheck(plan Plan, obs Observation) CheckResult {
	rule := plan.RuleSet.Availability
	c := CheckResult{ID: string(CheckAvailability), Kind: CheckAvailability, Severity: rule.Severity, Unit: "ratio"}
	w := obs.Workload
	switch {
	case w == nil || w.ObservedAt.IsZero():
		c.Status, c.ReasonCode, c.Explanation = CheckUnavailable, ReasonWorkloadUnseen, "the workload's availability was not observed"
		return c
	case w.ObservedAt.Before(obs.WindowStart) || w.ObservedAt.After(obs.Now) || w.DesiredReplicas < 0 || w.AvailableReplicas < 0 || w.UpdatedReplicas < 0:
		return inconclusive(c, ReasonSignalInvalid, "the workload observation is outside the verification window or malformed")
	}
	ratio := 1.0
	if w.DesiredReplicas > 0 {
		ratio = float64(w.AvailableReplicas) / float64(w.DesiredReplicas)
	}
	c.Observed = &ratio
	short := ratio < rule.MinAvailableRatio
	c.Limits = []Limit{{Type: "min_available_ratio", Value: rule.MinAvailableRatio, Exceeded: short}}
	unsettled := rule.RequireRolloutSettled && (w.ObservedGeneration < w.Generation || w.UpdatedReplicas < w.DesiredReplicas)
	switch {
	case short:
		c.Status, c.ReasonCode = CheckFail, ReasonReplicasShort
		c.Explanation = fmt.Sprintf("%d of %d replicas available, below the required ratio %.4g", w.AvailableReplicas, w.DesiredReplicas, rule.MinAvailableRatio)
	case unsettled:
		c.Status, c.ReasonCode = CheckFail, ReasonRolloutIncomplete
		c.Explanation = fmt.Sprintf("the rollout has not settled: generation %d observed of %d, %d of %d replicas updated", w.ObservedGeneration, w.Generation, w.UpdatedReplicas, w.DesiredReplicas)
	default:
		c.Status, c.ReasonCode = CheckPass, ReasonWithinLimits
		c.Explanation = fmt.Sprintf("%d of %d replicas available and the rollout is settled", w.AvailableReplicas, w.DesiredReplicas)
	}
	return c
}

func signalCheck(plan Plan, obs Observation, g gate, rule SignalRule) CheckResult {
	key := rule.Signal + "_" + rule.Statistic
	c := CheckResult{ID: "signal:" + rule.Signal + "/" + rule.Statistic, Kind: CheckSignal, Severity: rule.Severity, Signal: rule.Signal, Statistic: rule.Statistic, Unit: rule.Unit}
	if c.Unit == "" {
		c.Unit = plan.Baseline.Units[key]
	}
	a, status, code, why := observed(obs.After, key)
	if blockedCode, blockedWhy, blocked := g.globalBlock(); blocked {
		return inconclusive(c, blockedCode, blockedWhy)
	}
	if status != "" {
		c.Status, c.ReasonCode, c.Explanation = status, code, why
		return c
	}
	if blockedCode, blockedWhy, blocked := g.signalBlock(key); blocked {
		return inconclusive(c, blockedCode, blockedWhy)
	}
	c.Observed = &a
	exceeded := false
	switch rule.Mode {
	case "ratio":
		b, ok := plan.Baseline.Values[key]
		if !ok {
			return inconclusive(c, ReasonBaselineRejected, "the plan has no baseline value for "+key)
		}
		c.Baseline = &b
		exceeded = (b <= 0 && a > 0) || (b > 0 && a/b > rule.Threshold)
		c.Limits = []Limit{{Type: "ratio", Value: rule.Threshold, Exceeded: exceeded}}
	default:
		if b, ok := plan.Baseline.Values[key]; ok {
			c.Baseline = &b
		}
		exceeded = a > rule.Threshold
		c.Limits = []Limit{{Type: "absolute", Value: rule.Threshold, Exceeded: exceeded}}
	}
	if exceeded {
		c.Status, c.ReasonCode = CheckFail, ReasonLimitExceeded
		c.Explanation = fmt.Sprintf("%s %s exceeded its %s limit %.6g (observed %.6g)", rule.Signal, rule.Statistic, rule.Mode, rule.Threshold, a)
		return c
	}
	c.Status, c.ReasonCode, c.Explanation = CheckPass, ReasonWithinLimits, fmt.Sprintf("%s %s is within its %s limit %.6g (observed %.6g)", rule.Signal, rule.Statistic, rule.Mode, rule.Threshold, a)
	return c
}

// observed reads a numeric signal. A missing signal is unavailable and an
// unusable one is inconclusive; neither is ever treated as zero or as a pass.
func observed(snapshot plugin.MetricsSnapshot, key string) (value float64, status CheckStatus, code, why string) {
	if _, present := snapshot.Signals[key]; !present {
		return 0, CheckUnavailable, ReasonSignalMissing, fmt.Sprintf("post-action signal %q was not collected", key)
	}
	v, ok := numericSignal(snapshot, key)
	if !ok || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, CheckInconclusive, ReasonSignalInvalid, fmt.Sprintf("post-action signal %q is not a usable non-negative number", key)
	}
	return v, "", "", ""
}

func inconclusive(c CheckResult, code, why string) CheckResult {
	c.Status, c.ReasonCode, c.Explanation = CheckInconclusive, code, why
	return c
}

// applySeverity lets an advisory check report a problem without blocking: a
// failed, unavailable or inconclusive advisory check becomes a warning.
func applySeverity(c *CheckResult) {
	if c.Severity != SeverityAdvisory || c.Status == CheckPass {
		return
	}
	c.Explanation = fmt.Sprintf("advisory check did not pass (%s): %s", c.ReasonCode, c.Explanation)
	c.Status, c.ReasonCode = CheckWarn, ReasonAdvisoryOnly
}

// aggregate applies the documented precedence:
// failed > unavailable > inconclusive > warning > passed.
func aggregate(ev *Evaluation, rules RuleSet) {
	var failed, unavailable, inconclusiveChecks, warned []string
	for _, c := range ev.Checks {
		line := fmt.Sprintf("%s: %s: %s", c.ID, c.ReasonCode, c.Explanation)
		switch c.Status {
		case CheckFail:
			failed = append(failed, c.ID)
			ev.Reasons = append(ev.Reasons, line)
		case CheckUnavailable:
			unavailable = append(unavailable, c.ID)
			ev.Reasons = append(ev.Reasons, line)
		case CheckInconclusive:
			inconclusiveChecks = append(inconclusiveChecks, c.ID)
			ev.Reasons = append(ev.Reasons, line)
		case CheckWarn:
			warned = append(warned, c.ID)
			ev.Reasons = append(ev.Reasons, line)
		}
	}
	switch {
	case len(failed) > 0:
		ev.Outcome = OutcomeFailed
	case len(unavailable) > 0:
		ev.Outcome = OutcomeUnavailable
	case len(inconclusiveChecks) > 0:
		ev.Outcome = OutcomeInconclusive
	case len(warned) > 0:
		ev.Outcome = OutcomeWarning
		ev.RequiresReview = rules.WarningPolicy == WarningReview
	default:
		ev.Outcome = OutcomePassed
	}
	ev.Rollback = assessRollback(ev.Outcome, failed, rules)
}

func assessRollback(outcome Outcome, failed []string, rules RuleSet) RollbackAssessment {
	switch {
	case outcome != OutcomeFailed:
		return RollbackAssessment{Reason: "rollback is only considered when a mandatory safety check fails; the outcome is " + string(outcome)}
	case !rules.Rollback.OnFailure:
		return RollbackAssessment{Reason: "mandatory checks failed (" + strings.Join(failed, ", ") + "), but rollback on failure is not enabled"}
	}
	return RollbackAssessment{Eligible: true, Trigger: "verification_failed", Reason: "mandatory checks failed: " + strings.Join(failed, ", ")}
}

// statement is the only sentence that may describe a pass. It claims operational
// health over the tested window and nothing more.
func statement(ev Evaluation) string {
	window := fmt.Sprintf("%s to %s", ev.WindowStart.Format(time.RFC3339), ev.WindowEnd.Format(time.RFC3339))
	switch ev.Outcome {
	case OutcomePassed:
		return fmt.Sprintf("Operationally verified for %s: every mandatory check passed. This describes workload health in that window only.", window)
	case OutcomeWarning:
		return fmt.Sprintf("Mandatory checks passed for %s, but advisory checks did not all pass. This describes workload health in that window only.", window)
	case OutcomeFailed:
		return fmt.Sprintf("Not verified for %s: at least one mandatory safety check failed.", window)
	case OutcomeUnavailable:
		return fmt.Sprintf("Not verified for %s: required evidence was not available.", window)
	default:
		return fmt.Sprintf("Not verified for %s: the evidence is not sufficient to reach a conclusion.", window)
	}
}
