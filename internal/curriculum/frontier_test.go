package curriculum

import (
	"math"
	"testing"

	"github.com/pradeepppc/forge/internal/world"
)

func makeLoaded(id string, tier int, vt world.VerificationTier) *world.LoadedWorld {
	return &world.LoadedWorld{
		Spec: world.WorldSpec{
			World: world.WorldMeta{
				ID:               id,
				Version:          1,
				Tier:             tier,
				VerificationTier: vt,
				TimeoutSec:       60,
			},
		},
	}
}

func TestNew_Validation(t *testing.T) {
	w := []*world.LoadedWorld{makeLoaded("w1", 1, world.TierGold)}

	if _, err := New(nil, Config{}); err == nil {
		t.Fatalf("expected error for empty worlds")
	}
	if _, err := New([]*world.LoadedWorld{makeLoaded("s1", 1, world.TierSkipped)}, Config{}); err == nil {
		t.Fatalf("expected error for all-skipped worlds")
	}
	if _, err := New(w, Config{MinPassRate: math.NaN()}); err == nil {
		t.Fatalf("expected error for NaN MinPassRate")
	}
	if _, err := New(w, Config{MinPassRate: -0.1}); err == nil {
		t.Fatalf("expected error for negative MinPassRate")
	}
	if _, err := New(w, Config{PromoteThreshold: 1.5}); err == nil {
		t.Fatalf("expected error for PromoteThreshold > 1.0")
	}
	if _, err := New(w, Config{MinTierAttempts: -2}); err == nil {
		t.Fatalf("expected error for negative MinTierAttempts")
	}
}

func TestScheduler_FrontierFocusAndTierPromotion(t *testing.T) {
	worlds := []*world.LoadedWorld{
		makeLoaded("easy-t1", 1, world.TierGold),
		makeLoaded("frontier-t1", 1, world.TierGold),
		makeLoaded("hard-t2", 2, world.TierGold),
		makeLoaded("hard-t3", 3, world.TierGold),
		makeLoaded("skipped-w", 1, world.TierSkipped),
	}

	s, err := New(worlds, Config{
		MinPassRate:      0.10,
		MaxPassRate:      0.85,
		PromoteThreshold: 0.70,
		MinTierAttempts:  4,
		Seed:             7,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if s.Len() != 4 {
		t.Fatalf("expected 4 non-skipped worlds, got %d", s.Len())
	}
	if s.UnlockedTier() != 1 {
		t.Fatalf("expected initial unlocked tier 1, got %d", s.UnlockedTier())
	}

	// Pre-record outcomes on tier 2 via explicit world_id to test cascading promotion (tier 1 -> 2 -> 3).
	for i := 0; i < 4; i++ {
		_ = s.RecordOutcome("hard-t2", 1.0, true)
	}
	if s.UnlockedTier() != 1 {
		t.Fatalf("tier 1 not mastered yet, should still be tier 1, got %d", s.UnlockedTier())
	}

	for i := 0; i < 4; i++ {
		_ = s.RecordOutcome("easy-t1", 1.0, true)
	}
	// Tier 1 mastered (4/4) AND tier 2 already mastered (4/4) -> should cascade to tier 3!
	if s.UnlockedTier() != 3 {
		t.Fatalf("expected cascading promotion to tier 3, got %d", s.UnlockedTier())
	}

	_ = s.RecordOutcome("frontier-t1", 1.0, true)
	_ = s.RecordOutcome("frontier-t1", 0.2, false)
	_ = s.RecordOutcome("hard-t3", 0.0, false)
	_ = s.RecordOutcome("hard-t3", 0.0, false)

	// Sample 500 times: frontier-t1 should dominate over trivial (easy-t1, hard-t2) and 0% (hard-t3).
	counts := make(map[string]int)
	for i := 0; i < 500; i++ {
		w := s.Sample()
		counts[w.Spec.World.ID]++
	}
	if counts["frontier-t1"] <= counts["easy-t1"]*5 || counts["frontier-t1"] <= counts["hard-t3"]*5 {
		t.Fatalf("expected frontier-t1 to dominate sampling, got counts: %+v", counts)
	}

	if err := s.RecordOutcome("unknown", 1.0, true); err == nil {
		t.Fatalf("expected error for unknown world id")
	}
}
