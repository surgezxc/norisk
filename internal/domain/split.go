package domain

import (
	"bytes"
	"crypto/sha256"
	"sort"
)

// SplitCandidate represents an account eligible for cohort assignment.
type SplitCandidate struct {
	AccountID           int64
	ExternalID          string
	RiskScore           *int
	ExpectedLossMinor   int64
	LossBucket          string
	StickyCohort        string // "" | "work" | "control"
	HasActiveAssignment bool
	Erased              bool
}

// BucketCounts holds active work/control counts for one loss_bucket.
type BucketCounts struct {
	Work    int
	Control int
}

// SplitOptions defines deterministic stratified cohort split parameters.
type SplitOptions struct {
	ControlPercent int    // 0..50 (default 30 => split_pct = 70)
	MinLossMinor   int64  // >= 0
	VIPLossMinor   int64  // >= 0 (0 disables vip_work bypass)
	SplitSalt      string // optional salt for deterministic SHA-256 ordering
}

// SplitAssignment is the deterministic cohort decision for one candidate.
type SplitAssignment struct {
	AccountID         int64
	ExternalID        string
	Cohort            string
	LossBucket        string
	InitialScore      int
	ExpectedLossMinor int64
}

func splitHashKey(salt, externalID string) [32]byte {
	return sha256.Sum256([]byte(salt + ":" + externalID))
}

type hashedSplitCandidate struct {
	candidate SplitCandidate
	key       [32]byte
}

// AssignCohorts deterministically assigns work/control/vip_work cohorts using SHA-256 ordering
// and sticky cohorts per docs/csv-contract.md.
func AssignCohorts(candidates []SplitCandidate, existing map[string]BucketCounts, opts SplitOptions) []SplitAssignment {
	controlPct := opts.ControlPercent
	if controlPct < 0 {
		controlPct = 0
	}
	if controlPct > 50 {
		controlPct = 50
	}
	splitPct := 100 - controlPct

	salt := opts.SplitSalt
	if salt == "" {
		salt = DefaultSplitSalt
	}

	hashed := make([]hashedSplitCandidate, 0, len(candidates))
	for _, c := range candidates {
		if c.Erased || c.HasActiveAssignment || c.RiskScore == nil || *c.RiskScore < HighRiskThreshold {
			continue
		}
		if c.ExpectedLossMinor < opts.MinLossMinor {
			continue
		}
		hashed = append(hashed, hashedSplitCandidate{
			candidate: c,
			key:       splitHashKey(salt, c.ExternalID),
		})
	}

	sort.Slice(hashed, func(i, j int) bool {
		if cmp := bytes.Compare(hashed[i].key[:], hashed[j].key[:]); cmp != 0 {
			return cmp < 0
		}
		return hashed[i].candidate.ExternalID < hashed[j].candidate.ExternalID
	})

	counts := make(map[string]BucketCounts, len(existing)+4)
	for k, v := range existing {
		counts[k] = v
	}

	out := make([]SplitAssignment, 0, len(hashed))
	for _, h := range hashed {
		c := h.candidate
		bucket := c.LossBucket
		if bucket == "" || bucket == LossBucketNone {
			bucket = LossBucketForLoss(c.ExpectedLossMinor)
		}

		var cohort string
		if opts.VIPLossMinor > 0 && c.ExpectedLossMinor >= opts.VIPLossMinor {
			cohort = CohortVIPWork
		} else if controlPct > 0 && (c.StickyCohort == CohortWork || c.StickyCohort == CohortControl) {
			cohort = c.StickyCohort
			bc := counts[bucket]
			if cohort == CohortWork {
				bc.Work++
			} else {
				bc.Control++
			}
			counts[bucket] = bc
		} else {
			bc := counts[bucket]
			if bc.Work*(100-splitPct) <= bc.Control*splitPct {
				cohort = CohortWork
				bc.Work++
			} else {
				cohort = CohortControl
				bc.Control++
			}
			counts[bucket] = bc
		}

		out = append(out, SplitAssignment{
			AccountID:         c.AccountID,
			ExternalID:        c.ExternalID,
			Cohort:            cohort,
			LossBucket:        bucket,
			InitialScore:      *c.RiskScore,
			ExpectedLossMinor: c.ExpectedLossMinor,
		})
	}

	return out
}
