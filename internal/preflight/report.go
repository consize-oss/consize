// Package preflight turns the live checks an action plugin reports into a
// versioned, expiring report bound to the exact inputs it was produced from,
// and records that report in the audit history.
package preflight

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/pkg/plugin"
	"github.com/google/uuid"
)

const SchemaVersion = 1

// DefaultTTL is how long a passed report may be relied on.
const DefaultTTL = 5 * time.Minute

// TargetCheckID names the check whose observed values identify the live object.
const TargetCheckID = "workload"

// Stages say which point in the workflow asked for the checks.
const (
	StageDryRun     = "dry_run"
	StageSubmission = "submission"
	StageDispatch   = "dispatch"
	// StageOnDemand is a check an operator asked for. Its report is evidence
	// only: submission and dispatch run their own checks.
	StageOnDemand = "on_demand"
)

const (
	StatusPassed  = "passed"
	StatusBlocked = "blocked"
)

const (
	maxChecks = 32
	maxText   = 512
	// maxCompactCode bounds identifiers in a report too large to store whole.
	maxCompactCode = 96
	// Audit details above audit.DefaultMaxDetailsBytes are dropped whole, so a
	// report is compacted well before that.
	maxAuditBytes = 24 << 10
)

// PolicyBinding records which policy decision the checks ran under.
type PolicyBinding struct {
	PolicyID     string `json:"policy_id,omitempty"`
	Decision     string `json:"decision,omitempty"`
	ConfigDigest string `json:"config_digest,omitempty"`
	InputDigest  string `json:"input_digest,omitempty"`
}

func newID() string { return "preflight-" + uuid.NewString() }

// PlanDigest identifies the approved mutation. Live check results and the
// execution envelope are excluded because they are refreshed at dispatch.
func PlanDigest(plan plugin.ActionPlan) string {
	plan.Execution = nil
	plan.Preflight = nil
	data, err := json.Marshal(plan)
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

// Binding is everything a report is only valid for.
type Binding struct {
	// ID, when set, names the report and every audit event of this run, so a
	// caller can hand it out before the checks finish.
	ID                   string
	RecommendationID     int64
	ResourceID           string
	Mode                 string
	Actor                string
	Stage                string
	PluginID             string
	PluginVersion        string
	PluginArtifactDigest string
	PlanDigest           string
	Policy               policy.Decision
}

type Report struct {
	SchemaVersion        int                     `json:"schema_version"`
	ID                   string                  `json:"id"`
	RecommendationID     int64                   `json:"recommendation_id,omitempty"`
	ResourceID           string                  `json:"resource_id"`
	Mode                 string                  `json:"mode"`
	Actor                string                  `json:"actor,omitempty"`
	Stage                string                  `json:"stage,omitempty"`
	Status               string                  `json:"status"`
	ReasonCodes          []string                `json:"reason_codes,omitempty"`
	Checks               []plugin.PreflightCheck `json:"checks"`
	Policy               PolicyBinding           `json:"policy"`
	PluginID             string                  `json:"plugin_id,omitempty"`
	PluginVersion        string                  `json:"plugin_version,omitempty"`
	PluginArtifactDigest string                  `json:"plugin_artifact_digest,omitempty"`
	PlanDigest           string                  `json:"plan_digest,omitempty"`
	Target               map[string]any          `json:"target,omitempty"`
	CreatedAt            time.Time               `json:"created_at"`
	ExpiresAt            time.Time               `json:"expires_at"`
}

// Expired reports whether the report may no longer be relied on.
func (r Report) Expired(now time.Time) bool { return !now.Before(r.ExpiresAt) }

// Build creates a report. The status is blocked unless the checks satisfy
// plugin.RequirePreflight.
func Build(b Binding, checks []plugin.PreflightCheck, now time.Time, ttl time.Duration) Report {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	now = now.UTC()
	r := Report{
		SchemaVersion: SchemaVersion, ID: b.ID,
		RecommendationID: b.RecommendationID, ResourceID: b.ResourceID, Mode: b.Mode, Actor: b.Actor, Stage: b.Stage,
		Status:   StatusPassed,
		Policy:   PolicyBinding{PolicyID: b.Policy.PolicyID, Decision: b.Policy.Decision, ConfigDigest: b.Policy.ConfigDigest, InputDigest: b.Policy.InputDigest},
		PluginID: b.PluginID, PluginVersion: b.PluginVersion, PluginArtifactDigest: b.PluginArtifactDigest, PlanDigest: b.PlanDigest,
		CreatedAt: now, ExpiresAt: now.Add(ttl),
	}
	if r.ID == "" {
		r.ID = newID()
	}
	err := plugin.RequirePreflight(checks)
	if err == nil && len(checks) > maxChecks {
		err = errors.New("too many checks")
		checks = append([]plugin.PreflightCheck{{ID: "preflight", Status: plugin.CheckUnknown, ReasonCode: "too_many_checks", Message: "the plugin reported more checks than a report can hold"}}, checks...)
	}
	var rejected *plugin.PreflightError
	if errors.As(err, &rejected) && len(rejected.Checks) != 0 && len(checks) == 0 {
		checks = rejected.Checks
	}
	if err != nil {
		r.Status = StatusBlocked
	}
	if len(checks) > maxChecks {
		// Keep the reasons for a block ahead of anything that passed.
		checks = slices.Clone(checks)
		slices.SortStableFunc(checks, func(a, b plugin.PreflightCheck) int {
			switch {
			case a.Blocks() == b.Blocks():
				return 0
			case a.Blocks():
				return -1
			}
			return 1
		})
		checks = checks[:maxChecks]
	}
	r.Checks = make([]plugin.PreflightCheck, len(checks))
	for i, c := range checks {
		c.ID, c.Status, c.ReasonCode = clip(c.ID), clip(c.Status), clip(c.ReasonCode)
		// Plugins are not trusted to have redacted what they report.
		c.Message, c.Remediation = clip(redactText(c.Message)), clip(redactText(c.Remediation))
		c.Observed, c.Expected, c.Details = redactMap(c.Observed), redactMap(c.Expected), redactMap(c.Details)
		r.Checks[i] = c
		if c.Status != plugin.CheckPassed && c.ReasonCode != "" && !slices.Contains(r.ReasonCodes, c.ReasonCode) {
			r.ReasonCodes = append(r.ReasonCodes, c.ReasonCode)
		}
		if c.ID == TargetCheckID {
			r.Target = c.Observed
		}
	}
	slices.Sort(r.ReasonCodes)
	return r
}

func redactText(s string) string {
	out, _ := audit.Redact(s).(string)
	return out
}

func redactMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	// A round trip turns plugin-defined types into the shapes Redact walks.
	data, err := json.Marshal(m)
	var generic map[string]any
	if err != nil || json.Unmarshal(data, &generic) != nil {
		return nil
	}
	out, _ := audit.Redact(generic).(map[string]any)
	return out
}

func clip(s string) string {
	if len(s) <= maxText {
		return s
	}
	end := maxText
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

// compact drops free-form evidence, then messages, until the report fits in one
// audit event. Check IDs, statuses and reason codes are always kept.
func compact(r Report) Report {
	fits := func() bool {
		data, err := json.Marshal(r)
		return err == nil && len(data) <= maxAuditBytes
	}
	if fits() {
		return r
	}
	r.Checks = slices.Clone(r.Checks)
	for i := range r.Checks {
		r.Checks[i].Details, r.Checks[i].Observed, r.Checks[i].Expected = nil, nil, nil
	}
	if fits() {
		return r
	}
	r.Target = nil
	for i := range r.Checks {
		r.Checks[i].Message, r.Checks[i].Remediation = "", ""
	}
	if fits() {
		return r
	}
	short := func(s string) string {
		if len(s) <= maxCompactCode {
			return s
		}
		return strings.ToValidUTF8(s[:maxCompactCode], "")
	}
	for i := range r.Checks {
		c := &r.Checks[i]
		c.ID, c.Status, c.ReasonCode = short(c.ID), short(c.Status), short(c.ReasonCode)
	}
	r.ReasonCodes = slices.Clone(r.ReasonCodes)
	for i := range r.ReasonCodes {
		r.ReasonCodes[i] = short(r.ReasonCodes[i])
	}
	return r
}

// Recorder writes preflight audit events. A nil writer is an error: an action
// that cannot be audited must not proceed.
type Recorder struct{ Writer *audit.Writer }

// NewRecorder uses the store's audit support, if it has any.
func NewRecorder(store any) Recorder {
	if s, ok := store.(audit.Store); ok {
		return Recorder{audit.NewWriter(s)}
	}
	return Recorder{}
}

func (rec Recorder) append(ctx context.Context, b Binding, id, event string, result audit.Result, severity audit.Severity, reason, summary string, details map[string]any) error {
	if rec.Writer == nil {
		return errors.New("preflight audit writer is unavailable")
	}
	actor := audit.Actor{Type: "actor", ID: b.Actor}
	if b.Actor == "" {
		actor = audit.Actor{Type: "service", ID: "consize"}
	}
	correlation := audit.CorrelationFromContext(ctx)
	if correlation == "" {
		correlation = id
	}
	workflow := audit.WorkflowRefs{PreflightID: id, PluginID: b.PluginID, PolicyID: b.Policy.PolicyID}
	if b.RecommendationID != 0 {
		workflow.RecommendationID = fmt.Sprint(b.RecommendationID)
	}
	var resource *audit.ResourceRef
	if strings.TrimSpace(b.ResourceID) != "" {
		resource = &audit.ResourceRef{ID: b.ResourceID}
	}
	_, err := rec.Writer.Append(ctx, audit.Input{
		IdempotencyKey: id + ":" + event, Type: "preflight." + event, Family: audit.FamilyPreflight, Kind: audit.KindDecision,
		Actor: actor, Source: "preflight", Resource: resource, CorrelationID: correlation, Workflow: workflow,
		Result: result, Severity: severity, Visibility: audit.VisibilitySummary, ReasonCode: reason, Summary: summary,
		Details: details,
	})
	if err != nil {
		return fmt.Errorf("persist required preflight audit event: %w", err)
	}
	return nil
}

// Run audits the start, runs the live checks, and records the resulting report.
// It returns an error when the checks could not run or could not be audited.
// A blocked report is not an error; callers must test Status, and keep the
// report's checks rather than the plugin's unredacted ones.
func (rec Recorder) Run(ctx context.Context, b Binding, ttl time.Duration, now func() time.Time, checks func(context.Context) ([]plugin.PreflightCheck, error)) (Report, error) {
	// Every event of a run shares one ID, so a failure stays visible in the
	// same history as the reports.
	if b.ID == "" {
		b.ID = newID()
	}
	run := b.ID
	if err := rec.append(ctx, b, run, "started", audit.ResultRequested, audit.SeverityInfo, "preflight_started", "Preflight started", map[string]any{"operation": b.Stage, "mode": b.Mode}); err != nil {
		return Report{}, err
	}
	results, err := checks(ctx)
	if err != nil {
		// The error text may carry provider detail, so only the fact is kept.
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if auditErr := rec.append(recordCtx, b, run, "failed", audit.ResultFailed, audit.SeverityError, "preflight_failed", "Preflight could not run", map[string]any{"operation": b.Stage, "mode": b.Mode}); auditErr != nil {
			return Report{}, errors.Join(err, auditErr)
		}
		return Report{}, err
	}
	report := Build(b, results, now(), ttl)
	if err := rec.Record(ctx, b, report); err != nil {
		return Report{}, err
	}
	return report, nil
}

// Record stores the outcome of a built report.
func (rec Recorder) Record(ctx context.Context, b Binding, report Report) error {
	event, result, severity, summary := "passed", audit.ResultAllowed, audit.SeverityInfo, "Preflight passed"
	if report.Status != StatusPassed {
		event, result, severity, summary = "blocked", audit.ResultDenied, audit.SeverityWarning, "Preflight blocked the action"
	}
	return rec.append(ctx, b, report.ID, event, result, severity, "preflight_"+event, summary, map[string]any{"operation": report.Stage, "mode": report.Mode, "decision": compact(report)})
}

// Expire records that a passed report lapsed before it could be used. Repeat
// calls for the same report record it once.
func (rec Recorder) Expire(ctx context.Context, b Binding, report Report) error {
	if rec.Writer == nil {
		return errors.New("preflight audit writer is unavailable")
	}
	err := rec.append(ctx, b, report.ID, "expired", audit.ResultDenied, audit.SeverityWarning, "preflight_expired", "Preflight report expired", map[string]any{"operation": report.Stage, "mode": report.Mode})
	if err != nil && strings.Contains(err.Error(), "idempotency key reused") {
		return nil
	}
	return err
}
