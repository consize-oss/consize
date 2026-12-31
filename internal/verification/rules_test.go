package verification

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/bootstrap"
)

func TestDefaultRuleSetIsValidAndConservative(t *testing.T) {
	r := DefaultRuleSet()
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	if r.Memory.MaxRatio != 1.25 || r.CPU.MaxRatio != 1.5 || r.Restarts.MaxDelta != 0 || r.Schedule.MinWindow != 5*time.Minute {
		t.Fatalf("defaults changed: %+v", r)
	}
	if r.Version != RuleSetVersion {
		t.Fatal("rule set is not versioned")
	}
}

func TestRuleSetFromConfigUsesDefaultsAndOverrides(t *testing.T) {
	r, err := RuleSetFromConfig(bootstrap.VerificationConfig{})
	if err != nil || r.Digest() != DefaultRuleSet().Digest() && r.Schedule.MaxDeadline != DefaultMinWindow+DefaultVerifyTimeout {
		t.Fatalf("empty config must give defaults: %v %+v", err, r)
	}
	inc, avail := 4096.0, 0.5
	cfg := bootstrap.VerificationConfig{
		Wait: "10m", WarmUp: "2m", QueryStep: "30s", Timeout: "20m", ConsecutivePass: 3, ConsecutiveFail: 2,
		MaxMemoryP95IncreaseRatio: 1.1, MaxCPUP95IncreaseRatio: 1.2, MaxRestartIncrease: 1,
		MaxMemoryP95IncreaseBytes: &inc, MinAvailableRatio: &avail, WarningPolicy: WarningComplete,
		RollbackOnFailure: true, RollbackOnTimeout: true, MetricsPluginID: "prometheus-metrics",
		AdvisoryChecks: []string{"cpu_p95"},
	}
	r, err = RuleSetFromConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s := r.Schedule
	if s.MinWindow != 10*time.Minute || s.WarmUp != 2*time.Minute || s.QueryStep != 30*time.Second || s.ConsecutivePass != 3 || s.ConsecutiveFail != 2 {
		t.Fatalf("schedule: %+v", s)
	}
	if s.MaxDeadline != 32*time.Minute {
		t.Fatalf("deadline covers warm-up + window + timeout: %s", s.MaxDeadline)
	}
	if r.Memory.MaxRatio != 1.1 || *r.Memory.MaxIncrease != 4096 || r.CPU.Severity != SeverityAdvisory || r.Memory.Severity != SeverityMandatory || !r.Rollback.OnFailure || r.Availability.MinAvailableRatio != 0.5 {
		t.Fatalf("overrides not applied: %+v", r)
	}
}

func TestContradictoryOrUnsafeConfigurationIsRejected(t *testing.T) {
	neg, big := -1.0, 1e30
	zero := 0.0
	for name, cfg := range map[string]bootstrap.VerificationConfig{
		"ratio below one":          {MaxMemoryP95IncreaseRatio: 0.9},
		"ratio above bound":        {MaxCPUP95IncreaseRatio: 5000},
		"NaN ratio":                {MaxMemoryP95IncreaseRatio: math.NaN()},
		"infinite ratio":           {MaxCPUP95IncreaseRatio: math.Inf(1)},
		"negative restarts":        {MaxRestartIncrease: -1},
		"huge restarts":            {MaxRestartIncrease: 1e6},
		"negative absolute":        {MaxMemoryP95IncreaseBytes: &neg},
		"huge absolute":            {MaxCPUP95IncreaseCores: &big},
		"zero availability":        {MinAvailableRatio: &zero},
		"bad warning policy":       {WarningPolicy: "ignore"},
		"unknown advisory":         {AdvisoryChecks: []string{"disk"}},
		"all advisory":             {AdvisoryChecks: []string{"memory_p95", "cpu_p95", "restarts", "availability"}},
		"step longer than window":  {Wait: "5m", QueryStep: "10m"},
		"step too short":           {QueryStep: "1s"},
		"consecutive too many":     {ConsecutivePass: 50},
		"consecutive negative":     {ConsecutiveFail: -1},
		"unparseable wait":         {Wait: "soon"},
		"unparseable timeout":      {Timeout: "later"},
		"warm-up too long":         {WarmUp: "48h"},
		"window too short":         {Wait: "10s", QueryStep: "15s"},
		"deadline cannot fit pass": {Wait: "5m", Timeout: "1s", ConsecutivePass: 10, QueryStep: "5m"},
	} {
		if _, err := RuleSetFromConfig(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSignalRuleValidation(t *testing.T) {
	good := SignalRule{Signal: "latency_seconds", Statistic: "p95", Mode: "ratio", Threshold: 1.3, Severity: SeverityMandatory}
	mutate := func(f func(*SignalRule)) error {
		r := DefaultRuleSet()
		rule := good
		f(&rule)
		r.Signals = []SignalRule{rule}
		return r.Validate()
	}
	if err := mutate(func(*SignalRule) {}); err != nil {
		t.Fatal(err)
	}
	for name, f := range map[string]func(*SignalRule){
		"empty signal":    func(r *SignalRule) { r.Signal = "" },
		"bad statistic":   func(r *SignalRule) { r.Statistic = "avg" },
		"bad mode":        func(r *SignalRule) { r.Mode = "delta" },
		"ratio below one": func(r *SignalRule) { r.Threshold = 0.5 },
		"NaN threshold":   func(r *SignalRule) { r.Threshold = math.NaN() },
		"negative abs":    func(r *SignalRule) { r.Mode, r.Threshold = "absolute", -1 },
		"bad severity":    func(r *SignalRule) { r.Severity = "optional" },
	} {
		if mutate(f) == nil {
			t.Errorf("%s accepted", name)
		}
	}
	r := DefaultRuleSet()
	r.Signals = []SignalRule{good, good}
	if r.Validate() == nil {
		t.Error("duplicate signal check accepted")
	}
}

func TestDigestChangesWithAnyRule(t *testing.T) {
	a := DefaultRuleSet()
	b := DefaultRuleSet()
	if a.Digest() != b.Digest() {
		t.Fatal("digest is not stable")
	}
	b.Memory.MaxRatio = 1.26
	if a.Digest() == b.Digest() {
		t.Fatal("digest ignores a rule change")
	}
	b = DefaultRuleSet()
	b.Version = "consize.verification.rules/v2"
	if b.Validate() == nil {
		t.Fatal("an unknown rule set version must be rejected")
	}
}

func TestPolicyRequirementsCanOnlyTighten(t *testing.T) {
	loose := DefaultRuleSet()
	loose.Memory.MaxRatio = 2
	loose.CPU.Severity = SeverityAdvisory
	restart := 0.0
	tight, err := loose.Tighten(Requirements{MinWindow: 15 * time.Minute, MaxMemoryRatio: 1.1, MaxCPURatio: 3, MaxRestartDelta: &restart, ConsecutivePass: 2, MandatoryKinds: []CheckKind{CheckCPUP95}})
	if err != nil {
		t.Fatal(err)
	}
	if tight.Memory.MaxRatio != 1.1 || tight.CPU.MaxRatio != DefaultCPURatio || tight.CPU.Severity != SeverityMandatory || tight.Schedule.MinWindow != 15*time.Minute || tight.Schedule.ConsecutivePass != 2 {
		t.Fatalf("%+v", tight)
	}
	if loose.Memory.MaxRatio != 2 || loose.CPU.Severity != SeverityAdvisory {
		t.Fatal("Tighten modified the original")
	}
	strict := DefaultRuleSet()
	strict.Memory.MaxRatio = 1.05
	if out, _ := strict.Tighten(Requirements{MaxMemoryRatio: 1.5}); out.Memory.MaxRatio != 1.05 {
		t.Fatal("a requirement relaxed a stricter local limit")
	}
	if _, err = strict.Tighten(Requirements{MandatoryKinds: []CheckKind{"disk"}}); err == nil {
		t.Fatal("unsupported required kind accepted")
	}
}

func TestValidateConfigRejectsBadChecks(t *testing.T) {
	err := ValidateConfig(bootstrap.VerificationConfig{Checks: []bootstrap.VerificationCheck{{Signal: "x", Statistic: "p50", Mode: "absolute"}}})
	if err == nil || !strings.Contains(err.Error(), "x") {
		t.Fatal(err)
	}
}

func FuzzRuleSetFromConfig(f *testing.F) {
	f.Add(1.25, 1.5, 0.0, int64(300), int64(60), 1, 1)
	f.Add(math.NaN(), math.Inf(1), -1.0, int64(-5), int64(0), 0, 99)
	f.Fuzz(func(t *testing.T, mem, cpu, restarts float64, waitSec, stepSec int64, pass, fail int) {
		cfg := bootstrap.VerificationConfig{
			MaxMemoryP95IncreaseRatio: mem, MaxCPUP95IncreaseRatio: cpu, MaxRestartIncrease: restarts,
			Wait: time.Duration(waitSec * int64(time.Second)).String(), QueryStep: time.Duration(stepSec * int64(time.Second)).String(),
			ConsecutivePass: pass, ConsecutiveFail: fail,
		}
		r, err := RuleSetFromConfig(cfg)
		if err != nil {
			return
		}
		// Anything accepted must be safe: bounded, finite and able to conclude.
		for _, v := range []float64{r.Memory.MaxRatio, r.CPU.MaxRatio, r.Restarts.MaxDelta} {
			if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
				t.Fatalf("accepted unsafe value in %+v", r)
			}
		}
		if r.Memory.MaxRatio < 1 || r.CPU.MaxRatio < 1 || r.Schedule.MaxDeadline < r.Schedule.WarmUp+r.Schedule.MinWindow || r.Schedule.QueryStep > r.Schedule.MinWindow {
			t.Fatalf("accepted a rule set that cannot conclude: %+v", r)
		}
		if r.Validate() != nil {
			t.Fatal("accepted configuration fails its own validation")
		}
	})
}
