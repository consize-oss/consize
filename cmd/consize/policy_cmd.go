package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/pkg/resource"
)

// openPolicies loads the configured policy file and reloads it on SIGHUP.
func openPolicies(ctx context.Context, st any, cfg bootstrap.PolicyConfig) (*policy.Engine, error) {
	var record func(context.Context, policy.Event)
	if events, ok := st.(audit.Store); ok {
		record = auditPolicy(audit.NewWriter(events))
	}
	observer := func(ctx context.Context, event policy.Event) {
		warnUnmatched(ctx, st, event.Rules)
		if record != nil {
			record(ctx, event)
		}
	}
	if cfg.Path == "" {
		engine := policy.NewEngine()
		engine.Observe(observer)
		return engine, nil
	}
	engine, err := policy.Open(ctx, cfg.Path, observer)
	if err != nil {
		return nil, err
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGHUP)
	go func() {
		defer signal.Stop(signals)
		for {
			select {
			case <-ctx.Done():
				return
			case <-signals:
				if err := engine.Reload(ctx); err != nil {
					slog.Error("policy reload rejected; previous policy set stays active", "error", err)
				} else {
					slog.Info("policy reloaded", "config_digest", engine.Digest())
				}
			}
		}
	}()
	return engine, nil
}

// auditPolicy records policy events. Repeated evaluations with the same inputs,
// policy set and result share an idempotency key, so only changes are recorded.
func auditPolicy(writer *audit.Writer) func(context.Context, policy.Event) {
	return func(ctx context.Context, event policy.Event) {
		actor := audit.Actor{Type: "actor", ID: event.Actor}
		if event.Actor == "" {
			actor = audit.Actor{Type: "system", ID: "policy-engine"}
		}
		in := audit.Input{Type: event.Type, Family: audit.FamilyPolicy, Kind: audit.KindObservation, Timestamp: event.At, Actor: actor, Source: "policy-engine", Result: audit.ResultSucceeded, ReasonCode: "policy_configuration", Summary: "Policy configuration changed", Details: map[string]any{"digest": event.Digest}}
		if event.Type == policy.EventReloadFailed {
			in.Result, in.Severity, in.Summary = audit.ResultFailed, audit.SeverityError, "Policy reload rejected"
			in.Details["error_message"] = event.Error
		}
		if d := event.Decision; d != nil {
			sum := sha256.Sum256([]byte(d.ConfigDigest + d.InputDigest + d.EvaluatorVersion + d.Decision + actor.ID))
			in.ID = "policy-" + hex.EncodeToString(sum[:16])
			in.IdempotencyKey, in.CorrelationID = in.ID, in.ID
			in.Kind, in.Result, in.ReasonCode, in.Summary = audit.KindDecision, audit.ResultAllowed, "policy_evaluated", "Policy decision: "+d.Decision
			if d.Decision == policy.DecisionBlocked {
				in.Result = audit.ResultDenied
			}
			in.Resource = &audit.ResourceRef{ID: event.ResourceID}
			recorded := *d
			recorded.EvaluatedAt = nil // the event timestamp carries it
			trimForAudit(&recorded)
			in.Details = map[string]any{"decision": recorded}
		}
		if in.CorrelationID == "" {
			in.CorrelationID = "policy-configuration"
		}
		if in.Resource != nil && in.Resource.ID == "" {
			in.Resource = nil
		}
		parts := [][]policy.Rule{nil}
		if len(event.Rules) > 0 {
			parts = splitRules(event.Rules, audit.DefaultMaxDetailsBytes-2048)
		}
		for i, rules := range parts {
			if rules != nil {
				in.Details["policy_rule"], in.Details["part"], in.Details["parts"] = rules, i+1, len(parts)
				in.CorrelationID = event.Digest
			}
			if _, err := writer.Append(ctx, in); err != nil {
				slog.Warn("policy audit event not recorded", "type", event.Type, "error", err)
			}
		}
	}
}

// trimForAudit keeps a decision under the audit size limit, above which the
// audit layer drops all details. What explains a refusal is removed last.
func trimForAudit(d *policy.Decision) {
	fits := func() bool {
		raw, err := json.Marshal(d)
		return err == nil && len(raw) < audit.DefaultMaxDetailsBytes-1024
	}
	steps := []func(){
		func() { d.SkippedPolicies = nil },
		func() {
			var denies []policy.RuleResult
			for _, r := range d.MatchedPolicies {
				if r.Effect == policy.EffectDeny {
					denies = append(denies, r)
				}
			}
			d.MatchedPolicies = denies
		},
		func() {
			// Rule reasons that did not refuse anything go; violations stay.
			d.Reasons = slices.DeleteFunc(slices.Clone(d.Reasons), func(reason string) bool {
				return strings.HasPrefix(reason, "review required by") || strings.HasPrefix(reason, "verification required by")
			})
			codes := slices.Clone(d.ReasonCodes)
			slices.Sort(codes)
			d.ReasonCodes = slices.Compact(codes)
		},
		func() { d.MatchedPolicies = nil }, // deny ids remain in the reasons
		func() {
			if d.Input != nil {
				input := *d.Input
				input.Labels = nil
				d.Input = &input
			}
		},
		func() { d.Reasons = d.Reasons[:min(len(d.Reasons), 50)] },
	}
	for _, step := range steps {
		if fits() {
			return
		}
		step()
	}
}

// splitRules groups rules so that each group fits in one audit event. Parsing
// bounds the size of a single rule.
func splitRules(rules []policy.Rule, limit int) [][]policy.Rule {
	var parts [][]policy.Rule
	start, size := 0, 0
	for i, rule := range rules {
		raw, _ := json.Marshal(rule)
		if i > start && size+len(raw)+1 > limit {
			parts = append(parts, rules[start:i])
			start, size = i, 0
		}
		size += len(raw) + 1
	}
	return append(parts, rules[start:])
}

// warnUnmatched reports selector values that look like mistakes.
func warnUnmatched(ctx context.Context, st any, rules []policy.Rule) {
	inventory, ok := st.(interface {
		ListResources(context.Context) ([]resource.Resource, error)
	})
	if !ok || len(rules) == 0 {
		return
	}
	resources, err := inventory.ListResources(ctx)
	if err != nil {
		slog.Warn("policy selectors not checked against inventory", "error", err)
		return
	}
	for _, warning := range policy.Unmatched(rules, resources) {
		slog.Warn("policy selector matches nothing", "detail", warning)
	}
}
