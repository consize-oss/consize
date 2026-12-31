package store

// TechnicalImpact is the resource change a proposal makes. It is available with
// or without price data. Units are millicores for CPU and bytes for memory.
type TechnicalImpact struct {
	Resource            string  `json:"resource"`
	Unit                string  `json:"unit"`
	Container           string  `json:"container,omitempty"`
	CurrentRequest      int64   `json:"current_request"`
	ProposedRequest     int64   `json:"proposed_request"`
	ReductionPerReplica int64   `json:"reduction_per_replica"`
	ReductionRatio      float64 `json:"reduction_ratio"`
	// Replicas and TotalReduction are absent when the replica count is unknown.
	Replicas       *int64 `json:"replicas,omitempty"`
	TotalReduction *int64 `json:"total_reduction,omitempty"`
}

// RiskFactor is one observed reason for the operational risk level.
type RiskFactor struct {
	Code   string `json:"code"`
	Level  string `json:"level"`
	Detail string `json:"detail"`
}

// RiskAssessment records the inputs to the risk level at creation time. It is
// distinct from confidence (evidence strength) and policy (permission).
type RiskAssessment struct {
	Version string       `json:"version"`
	Level   string       `json:"level"`
	Factors []RiskFactor `json:"factors"`
	// NotAssessed names signals that had no data, so they are not read as safe.
	NotAssessed []string `json:"not_assessed,omitempty"`
}

const (
	RiskLow    = "low"
	RiskMedium = "medium"
	RiskHigh   = "high"

	EstimateAvailable   = "estimated"
	EstimateUnavailable = "unavailable"
)
