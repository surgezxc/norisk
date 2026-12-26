package report

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"math/big"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"norisk/internal/domain"
)

const (
	PortfolioTreemapWidth  = 960
	PortfolioTreemapHeight = 360
	PortfolioTopPlansLimit = 10

	PortfolioUnnamedPlanName = "Без тарифа"
	PortfolioOtherPlansName  = "Прочие тарифы"

	RiskLevelLow      = "low"
	RiskLevelMedium   = "medium"
	RiskLevelHigh     = "high"
	RiskLevelCritical = "critical"

	treemapTwoLineMinWidth         = 130
	treemapTwoLineMinHeight        = 58
	treemapCompactTwoLineMinWidth  = 74
	treemapCompactTwoLineMinHeight = 46
	treemapOneLineMinWidth         = 68
	treemapOneLineMinHeight        = 34
)

// PortfolioPlanTile represents one plan tile in the portfolio risk treemap and mobile list.
type PortfolioPlanTile struct {
	PlanName          string
	ShortName         string
	TotalMRRMinor     int64
	HighRiskMRRMinor  int64
	ExpectedLossMinor int64
	HighRiskSharePct  int
	RiskLevel         string
	AtRiskCustomers   int
	TotalCustomers    int
	PlansCount        int
	IsOther           bool
	IsUnnamed         bool
	Clickable         bool
	QueueURL          string
	TooltipText       string

	X          int
	Y          int
	Width      int
	Height     int
	LabelX     int
	LabelY     int
	MetricY    int
	ShowLabel  bool
	ShowMetric bool
	MRRLabel   string
	MetricText string
}

// PortfolioRiskMap holds the server-computed portfolio treemap by plan and mobile list items.
type PortfolioRiskMap struct {
	HasData           bool
	TotalMRRMinor     int64
	HighRiskMRRMinor  int64
	ExpectedLossMinor int64
	HighRiskSharePct  int
	TreemapWidth      int
	TreemapHeight     int
	Tiles             []PortfolioPlanTile
	Items             []PortfolioPlanTile
}

// PortfolioServiceRow is one paid active/suspended service row aggregated into the portfolio risk map.
type PortfolioServiceRow struct {
	AccountID         int64
	PlanName          string
	PriceMinor        int64
	PaymentTerm       string
	ServiceScore      sql.NullInt64
	ExpectedLossMinor sql.NullInt64
}

// PortfolioRiskQuery is the production SQL query used to load active/suspended paid services
// belonging to non-erased accounts.
const PortfolioRiskQuery = `
	SELECT s.account_id, s.plan_name, s.price_minor, s.payment_term, s.service_score, s.expected_loss_minor
	FROM services s
	JOIN accounts a ON a.id = s.account_id
	WHERE s.status IN ('active', 'suspended')
	  AND s.price_minor > 0
	  AND a.erased_at IS NULL
`

// BuildPortfolioRiskQuery returns the production SQL query for the portfolio risk map.
func BuildPortfolioRiskQuery() string {
	return PortfolioRiskQuery
}

func buildPortfolioRiskTx(ctx context.Context, tx *sql.Tx) (PortfolioRiskMap, error) {
	rows, err := tx.QueryContext(ctx, BuildPortfolioRiskQuery())
	if err != nil {
		return PortfolioRiskMap{}, fmt.Errorf("query portfolio risk services: %w", err)
	}
	defer rows.Close()

	var services []PortfolioServiceRow
	for rows.Next() {
		var r PortfolioServiceRow
		if err := rows.Scan(
			&r.AccountID,
			&r.PlanName,
			&r.PriceMinor,
			&r.PaymentTerm,
			&r.ServiceScore,
			&r.ExpectedLossMinor,
		); err != nil {
			return PortfolioRiskMap{}, fmt.Errorf("scan portfolio risk service: %w", err)
		}
		services = append(services, r)
	}
	if err := rows.Err(); err != nil {
		return PortfolioRiskMap{}, err
	}

	return BuildPortfolioRiskFromServices(services), nil
}

// BuildPortfolioRiskFromServices aggregates paid services by plan, collapses plans beyond top-10
// into "Прочие тарифы" with exact customer deduplication, and computes the 960x360 squarified treemap.
func BuildPortfolioRiskFromServices(services []PortfolioServiceRow) PortfolioRiskMap {
	type planKey struct {
		name    string
		unnamed bool
	}
	type planAgg struct {
		key               planKey
		totalMRRMinor     int64
		highRiskMRRMinor  int64
		expectedLossMinor int64
		totalAccounts     map[int64]struct{}
		atRiskAccounts    map[int64]struct{}
	}

	byPlan := make(map[planKey]*planAgg)
	var portfolioTotalMRR, portfolioHighRiskMRR, portfolioExpectedLoss int64

	for _, s := range services {
		mrrMinor := domain.MonthlyPriceMinor(s.PriceMinor, s.PaymentTerm)
		if mrrMinor <= 0 {
			continue
		}

		trimmed := strings.TrimSpace(s.PlanName)
		key := planKey{name: trimmed, unnamed: trimmed == ""}
		if key.unnamed {
			key.name = PortfolioUnnamedPlanName
		}

		ag, ok := byPlan[key]
		if !ok {
			ag = &planAgg{
				key:            key,
				totalAccounts:  make(map[int64]struct{}),
				atRiskAccounts: make(map[int64]struct{}),
			}
			byPlan[key] = ag
		}

		ag.totalMRRMinor += mrrMinor
		ag.totalAccounts[s.AccountID] = struct{}{}
		portfolioTotalMRR += mrrMinor

		if s.ServiceScore.Valid && s.ServiceScore.Int64 >= 70 {
			ag.highRiskMRRMinor += mrrMinor
			ag.atRiskAccounts[s.AccountID] = struct{}{}
			portfolioHighRiskMRR += mrrMinor
		}
		if s.ExpectedLossMinor.Valid && s.ExpectedLossMinor.Int64 > 0 {
			ag.expectedLossMinor += s.ExpectedLossMinor.Int64
			portfolioExpectedLoss += s.ExpectedLossMinor.Int64
		}
	}

	if len(byPlan) == 0 || portfolioTotalMRR <= 0 {
		return PortfolioRiskMap{
			HasData:       false,
			TreemapWidth:  PortfolioTreemapWidth,
			TreemapHeight: PortfolioTreemapHeight,
		}
	}

	aggs := make([]*planAgg, 0, len(byPlan))
	for _, ag := range byPlan {
		aggs = append(aggs, ag)
	}
	sort.Slice(aggs, func(i, j int) bool {
		if aggs[i].totalMRRMinor != aggs[j].totalMRRMinor {
			return aggs[i].totalMRRMinor > aggs[j].totalMRRMinor
		}
		if aggs[i].highRiskMRRMinor != aggs[j].highRiskMRRMinor {
			return aggs[i].highRiskMRRMinor > aggs[j].highRiskMRRMinor
		}
		if aggs[i].key.unnamed != aggs[j].key.unnamed {
			return !aggs[i].key.unnamed
		}
		return aggs[i].key.name < aggs[j].key.name
	})

	var items []PortfolioPlanTile
	if len(aggs) <= PortfolioTopPlansLimit {
		items = make([]PortfolioPlanTile, 0, len(aggs))
		for _, ag := range aggs {
			items = append(items, buildTileStats(
				ag.key.name,
				ag.totalMRRMinor,
				ag.highRiskMRRMinor,
				ag.expectedLossMinor,
				len(ag.atRiskAccounts),
				len(ag.totalAccounts),
				1,
				false,
				ag.key.unnamed,
			))
		}
	} else {
		items = make([]PortfolioPlanTile, 0, PortfolioTopPlansLimit+1)
		for _, ag := range aggs[:PortfolioTopPlansLimit] {
			items = append(items, buildTileStats(
				ag.key.name,
				ag.totalMRRMinor,
				ag.highRiskMRRMinor,
				ag.expectedLossMinor,
				len(ag.atRiskAccounts),
				len(ag.totalAccounts),
				1,
				false,
				ag.key.unnamed,
			))
		}

		var otherTotalMRR, otherHighRiskMRR, otherExpectedLoss int64
		otherTotalAcc := make(map[int64]struct{})
		otherAtRiskAcc := make(map[int64]struct{})
		rest := aggs[PortfolioTopPlansLimit:]
		for _, ag := range rest {
			otherTotalMRR += ag.totalMRRMinor
			otherHighRiskMRR += ag.highRiskMRRMinor
			otherExpectedLoss += ag.expectedLossMinor
			for accID := range ag.totalAccounts {
				otherTotalAcc[accID] = struct{}{}
			}
			for accID := range ag.atRiskAccounts {
				otherAtRiskAcc[accID] = struct{}{}
			}
		}
		items = append(items, buildTileStats(
			PortfolioOtherPlansName,
			otherTotalMRR,
			otherHighRiskMRR,
			otherExpectedLoss,
			len(otherAtRiskAcc),
			len(otherTotalAcc),
			len(rest),
			true,
			false,
		))
	}

	// Sort tiles strictly by TotalMRRMinor DESC for optimal squarified treemap proportions.
	treemapInput := make([]PortfolioPlanTile, len(items))
	copy(treemapInput, items)
	sort.SliceStable(treemapInput, func(i, j int) bool {
		if treemapInput[i].TotalMRRMinor != treemapInput[j].TotalMRRMinor {
			return treemapInput[i].TotalMRRMinor > treemapInput[j].TotalMRRMinor
		}
		if treemapInput[i].IsOther != treemapInput[j].IsOther {
			return !treemapInput[i].IsOther
		}
		if treemapInput[i].HighRiskMRRMinor != treemapInput[j].HighRiskMRRMinor {
			return treemapInput[i].HighRiskMRRMinor > treemapInput[j].HighRiskMRRMinor
		}
		return treemapInput[i].PlanName < treemapInput[j].PlanName
	})

	tiles := LayoutSquarifiedTreemap(treemapInput, PortfolioTreemapWidth, PortfolioTreemapHeight)

	return PortfolioRiskMap{
		HasData:           true,
		TotalMRRMinor:     portfolioTotalMRR,
		HighRiskMRRMinor:  portfolioHighRiskMRR,
		ExpectedLossMinor: portfolioExpectedLoss,
		HighRiskSharePct:  CalcHighRiskSharePct(portfolioHighRiskMRR, portfolioTotalMRR),
		TreemapWidth:      PortfolioTreemapWidth,
		TreemapHeight:     PortfolioTreemapHeight,
		Tiles:             tiles,
		Items:             items,
	}
}

func buildTileStats(
	name string,
	totalMRRMinor, highRiskMRRMinor, expectedLossMinor int64,
	atRiskCustomers, totalCustomers int,
	plansCount int,
	isOther, isUnnamed bool,
) PortfolioPlanTile {
	sharePct := CalcHighRiskSharePct(highRiskMRRMinor, totalMRRMinor)
	riskLevel := RiskLevelForSharePct(sharePct)
	clickable := !isOther && !isUnnamed
	queueURL := ""
	if clickable {
		queueURL = "/queue?tab=work&plan=" + url.QueryEscape(name)
	}

	mrrLabel := formatWholeOrExactRUB(totalMRRMinor)
	titlePrefix := name
	if isOther {
		titlePrefix = fmt.Sprintf("%s (%d %s)", name, plansCount, pluralPlansRU(plansCount))
	}
	tooltip := fmt.Sprintf(
		"%s — MRR: %s · Под риском (≥ 70): %s (%d%%) · Ожидаемые потери: %s · Клиенты под риском: %d из %d",
		titlePrefix,
		domain.FormatMoneyMinor(totalMRRMinor, domain.DefaultCurrency),
		domain.FormatMoneyMinor(highRiskMRRMinor, domain.DefaultCurrency),
		sharePct,
		domain.FormatMoneyMinor(expectedLossMinor, domain.DefaultCurrency),
		atRiskCustomers,
		totalCustomers,
	)

	return PortfolioPlanTile{
		PlanName:          name,
		ShortName:         name,
		TotalMRRMinor:     totalMRRMinor,
		HighRiskMRRMinor:  highRiskMRRMinor,
		ExpectedLossMinor: expectedLossMinor,
		HighRiskSharePct:  sharePct,
		RiskLevel:         riskLevel,
		AtRiskCustomers:   atRiskCustomers,
		TotalCustomers:    totalCustomers,
		PlansCount:        plansCount,
		IsOther:           isOther,
		IsUnnamed:         isUnnamed,
		Clickable:         clickable,
		QueueURL:          queueURL,
		TooltipText:       tooltip,
		MRRLabel:          mrrLabel,
	}
}

// CalcHighRiskSharePct returns HighRiskMRRMinor * 100 / TotalMRRMinor rounded half-away-from-zero
// using exact integer math, clamped to [0, 100].
func CalcHighRiskSharePct(highRiskMRRMinor, totalMRRMinor int64) int {
	if totalMRRMinor <= 0 || highRiskMRRMinor <= 0 {
		return 0
	}
	if highRiskMRRMinor >= totalMRRMinor {
		return 100
	}
	num := new(big.Int).Mul(big.NewInt(highRiskMRRMinor), big.NewInt(100))
	den := big.NewInt(totalMRRMinor)
	twoNum := new(big.Int).Lsh(num, 1)
	twoNum.Add(twoNum, den)
	twoDen := new(big.Int).Lsh(den, 1)
	res := new(big.Int).Quo(twoNum, twoDen)
	pct := int(res.Int64())
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

// RiskLevelForSharePct maps high-risk MRR share percentage (0..100) into 4 discrete risk buckets.
func RiskLevelForSharePct(pct int) string {
	switch {
	case pct < 10:
		return RiskLevelLow
	case pct < 30:
		return RiskLevelMedium
	case pct < 60:
		return RiskLevelHigh
	default:
		return RiskLevelCritical
	}
}

// LayoutSquarifiedTreemap computes non-overlapping integer SVG rectangles inside [0..width, 0..height]
// using the Bruls-Huizing-van Wijk squarified treemap algorithm.
func LayoutSquarifiedTreemap(input []PortfolioPlanTile, width, height int) []PortfolioPlanTile {
	if len(input) == 0 || width <= 0 || height <= 0 {
		return nil
	}

	tiles := make([]PortfolioPlanTile, len(input))
	copy(tiles, input)

	// Build a local slice of strictly positive weights (minimum 1) so remWeight > 0 on every step
	// and NaN/+Inf cannot occur even if a caller passes zero/negative MRR values.
	weights := make([]int64, len(tiles))
	var remWeight int64
	for i := range tiles {
		w := tiles[i].TotalMRRMinor
		if w <= 0 {
			w = 1
		}
		weights[i] = w
		remWeight += w
	}

	rx, ry, rw, rh := 0, 0, width, height
	idx := 0
	for idx < len(tiles) {
		if rw <= 0 || rh <= 0 || remWeight <= 0 {
			break
		}
		remCount := len(tiles) - idx
		if remCount == 1 {
			tiles[idx].X = rx
			tiles[idx].Y = ry
			tiles[idx].Width = rw
			tiles[idx].Height = rh
			applyTileLabelMetrics(&tiles[idx])
			break
		}

		verticalStrip := rw >= rh
		shortSide := float64(rh)
		maxRowLen := rh
		if !verticalStrip {
			shortSide = float64(rw)
			maxRowLen = rw
		}

		totalArea := float64(rw) * float64(rh)
		scale := totalArea / float64(remWeight)

		rowEnd := idx + 1
		rowWeightSum := weights[idx]
		rowAreas := []float64{math.Max(float64(weights[idx])*scale, 1e-9)}
		rowAreaSum := rowAreas[0]

		for rowEnd < len(tiles) && (rowEnd-idx) < maxRowLen {
			nextWeight := weights[rowEnd]
			nextArea := math.Max(float64(nextWeight)*scale, 1e-9)

			curWorst := worstAspectRatio(rowAreas, rowAreaSum, shortSide)
			candAreas := append(rowAreas, nextArea)
			candSum := rowAreaSum + nextArea
			candWorst := worstAspectRatio(candAreas, candSum, shortSide)

			remAfter := len(tiles) - rowEnd
			mustExpand := false
			if verticalStrip {
				mustExpand = rw > 1 && remAfter > (rw-1)*rh
			} else {
				mustExpand = rh > 1 && remAfter > rw*(rh-1)
			}

			if candWorst <= curWorst || mustExpand {
				rowAreas = candAreas
				rowAreaSum = candSum
				rowWeightSum += nextWeight
				rowEnd++
			} else {
				break
			}
		}

		hasRemaining := rowEnd < len(tiles)
		rowSlice := tiles[idx:rowEnd]
		rowWeights := make([]int64, len(rowSlice))
		for i := range rowSlice {
			rowWeights[i] = weights[idx+i]
		}

		if verticalStrip {
			stripW := rw
			if hasRemaining {
				remAfter := len(tiles) - rowEnd
				minRemW := (remAfter + rh - 1) / rh
				if minRemW < 1 {
					minRemW = 1
				}
				stripW = int(math.Round(rowAreaSum / float64(rh)))
				if stripW < 1 {
					stripW = 1
				}
				if rw > minRemW && stripW > rw-minRemW {
					stripW = rw - minRemW
				}
			}
			heights := allocateIntegerLengths(rowWeights, rh)
			curY := ry
			for i := range rowSlice {
				tiles[idx+i].X = rx
				tiles[idx+i].Y = curY
				tiles[idx+i].Width = stripW
				tiles[idx+i].Height = heights[i]
				applyTileLabelMetrics(&tiles[idx+i])
				curY += heights[i]
			}
			rx += stripW
			rw -= stripW
		} else {
			stripH := rh
			if hasRemaining {
				remAfter := len(tiles) - rowEnd
				minRemH := (remAfter + rw - 1) / rw
				if minRemH < 1 {
					minRemH = 1
				}
				stripH = int(math.Round(rowAreaSum / float64(rw)))
				if stripH < 1 {
					stripH = 1
				}
				if rh > minRemH && stripH > rh-minRemH {
					stripH = rh - minRemH
				}
			}
			widths := allocateIntegerLengths(rowWeights, rw)
			curX := rx
			for i := range rowSlice {
				tiles[idx+i].X = curX
				tiles[idx+i].Y = ry
				tiles[idx+i].Width = widths[i]
				tiles[idx+i].Height = stripH
				applyTileLabelMetrics(&tiles[idx+i])
				curX += widths[i]
			}
			ry += stripH
			rh -= stripH
		}

		remWeight -= rowWeightSum
		idx = rowEnd
	}

	return tiles
}

func worstAspectRatio(areas []float64, sum, side float64) float64 {
	if len(areas) == 0 || sum <= 0 || side <= 0 {
		return math.Inf(1)
	}
	sideSq := side * side
	sumSq := sum * sum
	worst := 0.0
	for _, a := range areas {
		if a <= 0 {
			continue
		}
		r1 := (sideSq * a) / sumSq
		r2 := sumSq / (sideSq * a)
		r := r1
		if r2 > r {
			r = r2
		}
		if r > worst {
			worst = r
		}
	}
	return worst
}

func allocateIntegerLengths(weights []int64, totalLen int) []int {
	n := len(weights)
	out := make([]int, n)
	if n == 0 || totalLen <= 0 {
		return out
	}
	if n == 1 {
		out[0] = totalLen
		return out
	}

	var sumW int64
	for _, w := range weights {
		if w > 0 {
			sumW += w
		}
	}
	if sumW <= 0 {
		base := totalLen / n
		rem := totalLen % n
		for i := range out {
			out[i] = base
			if i < rem {
				out[i]++
			}
		}
		return out
	}

	var cumW int64
	prevEnd := 0
	for i := 0; i < n-1; i++ {
		if weights[i] > 0 {
			cumW += weights[i]
		}
		end := int(math.Round(float64(cumW) / float64(sumW) * float64(totalLen)))
		if end < prevEnd {
			end = prevEnd
		}
		if end > totalLen {
			end = totalLen
		}
		out[i] = end - prevEnd
		prevEnd = end
	}
	out[n-1] = totalLen - prevEnd

	// Guarantee at least 1px per segment when totalLen >= n by borrowing from the largest segment.
	if totalLen >= n {
		for i := range out {
			if out[i] > 0 {
				continue
			}
			maxIdx := -1
			maxVal := 1
			for j := range out {
				if out[j] > maxVal {
					maxVal = out[j]
					maxIdx = j
				}
			}
			if maxIdx >= 0 {
				out[maxIdx]--
				out[i] = 1
			}
		}
	}
	return out
}

func applyTileLabelMetrics(t *PortfolioPlanTile) {
	if t.Width < treemapOneLineMinWidth || t.Height < treemapOneLineMinHeight {
		t.ShowLabel = false
		t.ShowMetric = false
		t.ShortName = ""
		t.MetricText = ""
		return
	}

	padX := 10
	if t.Width < treemapTwoLineMinWidth {
		padX = 8
	}
	t.LabelX = t.X + padX

	if t.Height < treemapTwoLineMinHeight {
		t.LabelY = t.Y + 20
		t.MetricY = t.Y + 37
	} else {
		t.LabelY = t.Y + 22
		t.MetricY = t.Y + 40
	}

	availW := t.Width - padX*2
	maxLabelChars := availW / 8
	if maxLabelChars < 4 {
		t.ShowLabel = false
		t.ShowMetric = false
		t.ShortName = ""
		t.MetricText = ""
		return
	}

	t.ShowLabel = true
	t.ShortName = truncateRunes(t.PlanName, maxLabelChars)

	if t.Width >= treemapCompactTwoLineMinWidth && t.Height >= treemapCompactTwoLineMinHeight {
		t.ShowMetric = true
		fullMetric := fmt.Sprintf("%s · %d%%", t.MRRLabel, t.HighRiskSharePct)
		maxMetricChars := availW / 7
		if t.Width >= treemapTwoLineMinWidth && utf8.RuneCountInString(fullMetric) <= maxMetricChars {
			t.MetricText = fullMetric
		} else {
			t.MetricText = fmt.Sprintf("%d%%", t.HighRiskSharePct)
		}
	} else {
		t.ShowMetric = false
		t.MetricText = ""
	}
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		return "…"
	}
	return string(runes[:maxRunes-1]) + "…"
}

func formatWholeOrExactRUB(minor int64) string {
	if minor%100 != 0 {
		return domain.FormatMoneyMinor(minor, domain.DefaultCurrency)
	}
	neg := minor < 0
	absWhole := uint64(minor / 100)
	if neg {
		if minor == math.MinInt64 {
			absWhole = uint64(-(minor / 100))
		} else {
			absWhole = uint64(-minor) / 100
		}
	}
	wholeStr := strconv.FormatUint(absWhole, 10)
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	rem := len(wholeStr) % 3
	if rem > 0 {
		b.WriteString(wholeStr[:rem])
		if rem < len(wholeStr) {
			b.WriteByte(' ')
		}
	}
	for i := rem; i < len(wholeStr); i += 3 {
		if i > rem {
			b.WriteByte(' ')
		}
		b.WriteString(wholeStr[i : i+3])
	}
	b.WriteString(" ₽")
	return b.String()
}

func pluralPlansRU(n int) string {
	mod100 := n % 100
	mod10 := n % 10
	if mod100 >= 11 && mod100 <= 14 {
		return "тарифов"
	}
	switch mod10 {
	case 1:
		return "тариф"
	case 2, 3, 4:
		return "тарифа"
	default:
		return "тарифов"
	}
}
