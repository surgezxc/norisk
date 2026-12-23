package domain_test

import (
	"fmt"
	"testing"

	"norisk/internal/domain"
)

func intPtr(v int) *int { return &v }

func TestAssignCohorts_GoldenSnapshot1_DeterministicOrder(t *testing.T) {
	// Source: docs/csv-contract.md section 4 & docs/fixtures/expected.json.
	// Deliberately pass candidates out of order to verify sorting by external_id ASC.
	candidates := []domain.SplitCandidate{
		{AccountID: 5, ExternalID: "acc_105", RiskScore: intPtr(74), ExpectedLossMinor: 338_000, LossBucket: domain.LossBucketMid},
		{AccountID: 2, ExternalID: "acc_102", RiskScore: intPtr(70), ExpectedLossMinor: 105_000, LossBucket: domain.LossBucketMid},
		{AccountID: 3, ExternalID: "acc_103", RiskScore: intPtr(28), ExpectedLossMinor: 84_000, LossBucket: domain.LossBucketNone},
		{AccountID: 4, ExternalID: "acc_104", RiskScore: nil, ExpectedLossMinor: 0, LossBucket: domain.LossBucketNone},
		{AccountID: 1, ExternalID: "acc_101", RiskScore: intPtr(75), ExpectedLossMinor: 375_000, LossBucket: domain.LossBucketMid},
	}

	got := domain.AssignCohorts(candidates, nil, domain.SplitOptions{
		ControlPercent: 30,
		MinLossMinor:   0,
		VIPLossMinor:   0,
	})

	if len(got) != 3 {
		t.Fatalf("expected 3 assignments, got %d: %+v", len(got), got)
	}

	want := []struct {
		extID  string
		cohort string
		bucket string
	}{
		{"acc_101", domain.CohortWork, domain.LossBucketMid},
		{"acc_105", domain.CohortControl, domain.LossBucketMid},
		{"acc_102", domain.CohortWork, domain.LossBucketMid},
	}

	for i, w := range want {
		if got[i].ExternalID != w.extID || got[i].Cohort != w.cohort || got[i].LossBucket != w.bucket {
			t.Errorf("assignment[%d] = %+v, want %+v", i, got[i], w)
		}
	}
}

func TestAssignCohorts_RatiosAndVIPBoundary(t *testing.T) {
	make10 := func(loss int64) []domain.SplitCandidate {
		out := make([]domain.SplitCandidate, 10)
		for i := 0; i < 10; i++ {
			out[i] = domain.SplitCandidate{
				AccountID:         int64(i + 1),
				ExternalID:        fmt.Sprintf("acc_%02d", i+1),
				RiskScore:         intPtr(80),
				ExpectedLossMinor: loss,
				LossBucket:        domain.LossBucketForLoss(loss),
			}
		}
		return out
	}

	t.Run("70/30 ratio yields 7 work and 3 control", func(t *testing.T) {
		res := domain.AssignCohorts(make10(200_000), nil, domain.SplitOptions{ControlPercent: 30})
		w, c := 0, 0
		for _, a := range res {
			if a.Cohort == domain.CohortWork {
				w++
			} else if a.Cohort == domain.CohortControl {
				c++
			}
		}
		if w != 7 || c != 3 {
			t.Fatalf("expected 7 work / 3 control, got %d / %d", w, c)
		}
	})

	t.Run("50/50 ratio yields 5 work and 5 control", func(t *testing.T) {
		res := domain.AssignCohorts(make10(200_000), nil, domain.SplitOptions{ControlPercent: 50})
		w, c := 0, 0
		for _, a := range res {
			if a.Cohort == domain.CohortWork {
				w++
			} else if a.Cohort == domain.CohortControl {
				c++
			}
		}
		if w != 5 || c != 5 {
			t.Fatalf("expected 5 work / 5 control, got %d / %d", w, c)
		}
	})

	t.Run("100/0 mode assigns all to work", func(t *testing.T) {
		res := domain.AssignCohorts(make10(200_000), nil, domain.SplitOptions{ControlPercent: 0})
		for _, a := range res {
			if a.Cohort != domain.CohortWork {
				t.Fatalf("expected all work in 100/0 mode, got %+v", a)
			}
		}
	})

	t.Run("VIP boundary is strictly >= and does not affect work/control counters", func(t *testing.T) {
		vipThreshold := int64(2_000_000)
		candidates := []domain.SplitCandidate{
			{AccountID: 1, ExternalID: "acc_01", RiskScore: intPtr(85), ExpectedLossMinor: vipThreshold, LossBucket: domain.LossBucketVIP},
			{AccountID: 2, ExternalID: "acc_02", RiskScore: intPtr(85), ExpectedLossMinor: vipThreshold - 1, LossBucket: domain.LossBucketHigh},
			{AccountID: 3, ExternalID: "acc_03", RiskScore: intPtr(85), ExpectedLossMinor: vipThreshold + 500, LossBucket: domain.LossBucketVIP},
			{AccountID: 4, ExternalID: "acc_04", RiskScore: intPtr(85), ExpectedLossMinor: 100_000, LossBucket: domain.LossBucketMid, HasActiveAssignment: true},
			{AccountID: 5, ExternalID: "acc_05", RiskScore: intPtr(85), ExpectedLossMinor: 100_000, LossBucket: domain.LossBucketMid, Erased: true},
		}
		res := domain.AssignCohorts(candidates, nil, domain.SplitOptions{
			ControlPercent: 30,
			MinLossMinor:   100_000,
			VIPLossMinor:   vipThreshold,
		})
		if len(res) != 3 {
			t.Fatalf("expected 3 eligible assignments, got %d: %+v", len(res), res)
		}
		byExt := make(map[string]domain.SplitAssignment, len(res))
		for _, a := range res {
			byExt[a.ExternalID] = a
		}
		if a := byExt["acc_01"]; a.Cohort != domain.CohortVIPWork {
			t.Errorf("expected acc_01 == threshold to be vip_work, got %+v", a)
		}
		if a := byExt["acc_02"]; a.Cohort != domain.CohortWork {
			t.Errorf("expected acc_02 (threshold-1) to be work (not vip_work), got %+v", a)
		}
		if a := byExt["acc_03"]; a.Cohort != domain.CohortVIPWork {
			t.Errorf("expected acc_03 > threshold to be vip_work, got %+v", a)
		}
	})
}
