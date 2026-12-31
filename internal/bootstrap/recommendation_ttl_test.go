package bootstrap

import (
	"testing"
	"time"
)

func TestRecommendationTTL(t *testing.T) {
	for value, want := range map[string]time.Duration{"": DefaultRecommendationTTL, "1m": time.Minute, "720h": 720 * time.Hour, "90m": 90 * time.Minute} {
		got, err := RecommenderConfig{RecommendationTTL: value}.TTL()
		if err != nil || got != want {
			t.Errorf("%q = %v, %v", value, got, err)
		}
	}
	for _, value := range []string{"59s", "721h", "-1h", "0", "1d", "soon"} {
		if _, err := (RecommenderConfig{RecommendationTTL: value}).TTL(); err == nil {
			t.Errorf("%q accepted", value)
		}
	}
}
