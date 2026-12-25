package curriculum

import (
	"fmt"
	"math"
	"math/rand"
	"sort"
	"sync"

	"github.com/pradeepppc/forge/internal/world"
)

// Config tunes the online frontier sampling band and CL-ladder tier promotion.
type Config struct {
	MinPassRate      float64 // lower edge of active learning frontier (default 0.10)
	MaxPassRate      float64 // upper edge of active learning frontier (default 0.85)
	EpsilonFloor     float64 // minimum sampling weight outside the frontier (default 0.05)
	UnseenWeight     float64 // exploration weight for worlds with 0 attempts (default 1.50)
	PromoteThreshold float64 // mean tier pass rate required to unlock next tier (default 0.70)
	MinTierAttempts  int     // minimum total attempts in current tier before promoting (default 4)
	Seed             int64   // deterministic RNG seed (default 42)
}

// WorldStats is a point-in-time snapshot of a world's RL training statistics.
type WorldStats struct {
	WorldID          string                 `json:"world_id"`
	Tier             int                    `json:"tier"`
	VerificationTier world.VerificationTier `json:"verification_tier"`
	Attempts         int                    `json:"attempts"`
	Solves           int                    `json:"solves"`
	PassRate         float64                `json:"pass_rate"`
	MeanReward       float64                `json:"mean_reward"`
	RewardStd        float64                `json:"reward_std"`
	InFrontier       bool                   `json:"in_frontier"`
	Unlocked         bool                   `json:"unlocked"`
}

type worldEntry struct {
	loaded    *world.LoadedWorld
	attempts  int
	solves    int
	rewardSum float64
	rewardSq  float64
}

// Scheduler performs thread-safe online frontier sampling and CL-ladder tier promotion.
type Scheduler struct {
	mu           sync.Mutex
	cfg          Config
	rng          *rand.Rand
	entries      map[string]*worldEntry
	orderedIDs   []string
	tiers        []int
	unlockedTier int
}

// New creates a frontier curriculum Scheduler over the provided worlds (excluding verification_tier == skipped).
func New(worlds []*world.LoadedWorld, cfg Config) (*Scheduler, error) {
	for _, f := range []struct {
		name string
		val  float64
	}{
		{"MinPassRate", cfg.MinPassRate},
		{"MaxPassRate", cfg.MaxPassRate},
		{"EpsilonFloor", cfg.EpsilonFloor},
		{"UnseenWeight", cfg.UnseenWeight},
		{"PromoteThreshold", cfg.PromoteThreshold},
	} {
		if math.IsNaN(f.val) || math.IsInf(f.val, 0) || f.val < 0 {
			return nil, fmt.Errorf("config.%s must be a finite non-negative number (got %v)", f.name, f.val)
		}
	}
	if cfg.MinTierAttempts < 0 {
		return nil, fmt.Errorf("config.MinTierAttempts must be >= 0 (got %d)", cfg.MinTierAttempts)
	}

	if cfg.MinPassRate == 0 {
		cfg.MinPassRate = 0.10
	}
	if cfg.MaxPassRate == 0 {
		cfg.MaxPassRate = 0.85
	}
	if cfg.MinPassRate >= cfg.MaxPassRate || cfg.MaxPassRate > 1.0 {
		return nil, fmt.Errorf("invalid frontier band [%.2f, %.2f]", cfg.MinPassRate, cfg.MaxPassRate)
	}
	if cfg.EpsilonFloor == 0 {
		cfg.EpsilonFloor = 0.05
	}
	if cfg.UnseenWeight == 0 {
		cfg.UnseenWeight = 1.50
	}
	if cfg.PromoteThreshold == 0 {
		cfg.PromoteThreshold = 0.70
	}
	if cfg.PromoteThreshold > 1.0 {
		return nil, fmt.Errorf("config.PromoteThreshold must be <= 1.0 (got %v)", cfg.PromoteThreshold)
	}
	if cfg.MinTierAttempts == 0 {
		cfg.MinTierAttempts = 4
	}
	if cfg.Seed == 0 {
		cfg.Seed = 42
	}

	entries := make(map[string]*worldEntry, len(worlds))
	tierSet := make(map[int]struct{})
	var ids []string

	for _, w := range worlds {
		if w == nil || w.Spec.World.VerificationTier == world.TierSkipped {
			continue
		}
		id := w.Spec.World.ID
		if _, dup := entries[id]; dup {
			return nil, fmt.Errorf("duplicate world id %q in curriculum", id)
		}
		entries[id] = &worldEntry{loaded: w}
		ids = append(ids, id)
		tierSet[w.Spec.World.Tier] = struct{}{}
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("curriculum requires at least one non-skipped world")
	}

	sort.Strings(ids)
	tiers := make([]int, 0, len(tierSet))
	for t := range tierSet {
		tiers = append(tiers, t)
	}
	sort.Ints(tiers)

	return &Scheduler{
		cfg:          cfg,
		rng:          rand.New(rand.NewSource(cfg.Seed)),
		entries:      entries,
		orderedIDs:   ids,
		tiers:        tiers,
		unlockedTier: tiers[0],
	}, nil
}

// Get returns a LoadedWorld by ID if registered in the scheduler.
func (s *Scheduler) Get(worldID string) (*world.LoadedWorld, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[worldID]
	if !ok {
		return nil, false
	}
	return e.loaded, true
}

// Len returns the number of active worlds in the scheduler.
func (s *Scheduler) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

// UnlockedTier returns the highest CL-ladder tier currently unlocked for sampling.
func (s *Scheduler) UnlockedTier() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unlockedTier
}

// Sample selects a world weighted toward unseen worlds and the active 0 < pass@k < 1 frontier
// among currently unlocked CL-ladder tiers.
func (s *Scheduler) Sample() *world.LoadedWorld {
	s.mu.Lock()
	defer s.mu.Unlock()

	type candidate struct {
		w      *world.LoadedWorld
		weight float64
	}
	cands := make([]candidate, 0, len(s.orderedIDs))
	totalWeight := 0.0

	for _, id := range s.orderedIDs {
		e := s.entries[id]
		if e.loaded.Spec.World.Tier > s.unlockedTier {
			continue
		}
		w := s.computeWeight(e)
		cands = append(cands, candidate{w: e.loaded, weight: w})
		totalWeight += w
	}

	if len(cands) == 0 {
		return s.entries[s.orderedIDs[0]].loaded
	}
	if totalWeight <= 0 {
		return cands[s.rng.Intn(len(cands))].w
	}

	pick := s.rng.Float64() * totalWeight
	acc := 0.0
	for _, c := range cands {
		acc += c.weight
		if pick <= acc {
			return c.w
		}
	}
	return cands[len(cands)-1].w
}

// RecordOutcome updates rolling statistics for worldID and promotes unlockedTier if the current tier is mastered.
func (s *Scheduler) RecordOutcome(worldID string, reward float64, allPassed bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	e, ok := s.entries[worldID]
	if !ok {
		return fmt.Errorf("unknown world id %q", worldID)
	}
	if math.IsNaN(reward) || math.IsInf(reward, 0) {
		reward = 0
	}
	if reward < 0 {
		reward = 0
	}
	if reward > 1 {
		reward = 1
	}

	e.attempts++
	if allPassed {
		e.solves++
	}
	e.rewardSum += reward
	e.rewardSq += reward * reward

	s.maybePromoteTierLocked()
	return nil
}

// Stats returns a deterministic, sorted snapshot of all worlds' curriculum statistics.
func (s *Scheduler) Stats() []WorldStats {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]WorldStats, 0, len(s.orderedIDs))
	for _, id := range s.orderedIDs {
		e := s.entries[id]
		pr, mean, std := entryMetrics(e)
		inFrontier := e.attempts > 0 && pr >= s.cfg.MinPassRate && pr <= s.cfg.MaxPassRate
		out = append(out, WorldStats{
			WorldID:          id,
			Tier:             e.loaded.Spec.World.Tier,
			VerificationTier: e.loaded.Spec.World.VerificationTier,
			Attempts:         e.attempts,
			Solves:           e.solves,
			PassRate:         pr,
			MeanReward:       mean,
			RewardStd:        std,
			InFrontier:       inFrontier,
			Unlocked:         e.loaded.Spec.World.Tier <= s.unlockedTier,
		})
	}
	return out
}

func (s *Scheduler) computeWeight(e *worldEntry) float64 {
	if e.attempts == 0 {
		return s.cfg.UnseenWeight
	}
	pr, _, std := entryMetrics(e)
	if pr >= s.cfg.MinPassRate && pr <= s.cfg.MaxPassRate {
		distFromMid := math.Abs(pr - 0.5)
		frontierWeight := 1.0 - distFromMid + std
		if frontierWeight < s.cfg.EpsilonFloor {
			return s.cfg.EpsilonFloor
		}
		return frontierWeight
	}
	return s.cfg.EpsilonFloor
}

// maybePromoteTierLocked advances unlockedTier across one or more tiers whose aggregate pass rate
// meets PromoteThreshold with at least MinTierAttempts.
func (s *Scheduler) maybePromoteTierLocked() {
	for {
		nextIdx := -1
		for i, t := range s.tiers {
			if t > s.unlockedTier {
				nextIdx = i
				break
			}
		}
		if nextIdx < 0 {
			return
		}

		var tierAttempts, tierSolves int
		for _, e := range s.entries {
			if e.loaded.Spec.World.Tier == s.unlockedTier {
				tierAttempts += e.attempts
				tierSolves += e.solves
			}
		}
		if tierAttempts < s.cfg.MinTierAttempts {
			return
		}
		if float64(tierSolves)/float64(tierAttempts) < s.cfg.PromoteThreshold {
			return
		}
		s.unlockedTier = s.tiers[nextIdx]
	}
}

func entryMetrics(e *worldEntry) (passRate, meanReward, rewardStd float64) {
	if e.attempts == 0 {
		return 0, 0, 0
	}
	n := float64(e.attempts)
	passRate = float64(e.solves) / n
	meanReward = e.rewardSum / n
	variance := (e.rewardSq / n) - (meanReward * meanReward)
	if variance < 0 {
		variance = 0
	}
	rewardStd = math.Sqrt(variance)
	return passRate, meanReward, rewardStd
}
