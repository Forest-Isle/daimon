package retrievaleval

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/Forest-Isle/daimon/internal/world"
)

// LabeledQuery is one deterministic retrieval evaluation case.
type LabeledQuery struct {
	Name  string
	Text  string
	Gold  map[string]bool
	Limit int
}

// QualityMetrics contains ranking quality for one labeled query.
type QualityMetrics struct {
	Recall    float64
	Precision float64
	F1        float64
	MRR       float64
	NDCG      float64
}

// QueryResult preserves the evidence behind aggregate metrics so regressions
// can be diagnosed without rerunning an evaluation under a debugger.
type QueryResult struct {
	Name    string
	Text    string
	Metrics QualityMetrics
	HitIDs  []string
	Tokens  int
	Latency time.Duration
}

// SystemReport summarizes retrieval quality over a labeled query set.
type SystemReport struct {
	Recall         float64
	Precision      float64
	F1             float64
	MRR            float64
	NDCG           float64
	TokensPerQuery float64
	LatencyP50     time.Duration
	LatencyP95     time.Duration
	StoreSize      int
	Queries        []QueryResult
}

// Ranker retrieves world hits for a query.
type Ranker func(ctx context.Context, q world.Query) ([]world.Hit, error)

// Metrics computes deterministic lexical retrieval metrics against gold hit IDs.
func Metrics(hits []world.Hit, gold map[string]bool) (recall, precision, f1, mrr float64) {
	metrics := CalculateMetrics(hits, gold)
	return metrics.Recall, metrics.Precision, metrics.F1, metrics.MRR
}

// CalculateMetrics computes deterministic binary-relevance metrics. NDCG uses
// the returned hit count as its cutoff, matching the other metrics in this
// package and allowing rankers with different limits to be compared directly.
func CalculateMetrics(hits []world.Hit, gold map[string]bool) QualityMetrics {
	var metrics QualityMetrics
	goldTotal := relevantLabelCount(gold)
	hitGold := 0
	firstRank := 0
	seen := make(map[string]bool, min(len(hits), goldTotal))
	for i, hit := range hits {
		if gold[hit.ID] && !seen[hit.ID] {
			seen[hit.ID] = true
			hitGold++
			if firstRank == 0 {
				firstRank = i + 1
			}
		}
	}
	if goldTotal > 0 {
		metrics.Recall = float64(hitGold) / float64(goldTotal)
	}
	if len(hits) > 0 {
		metrics.Precision = float64(hitGold) / float64(len(hits))
	}
	if metrics.Recall+metrics.Precision > 0 {
		metrics.F1 = 2 * metrics.Recall * metrics.Precision / (metrics.Recall + metrics.Precision)
	}
	if firstRank > 0 {
		metrics.MRR = 1 / float64(firstRank)
	}
	metrics.NDCG = ndcg(hits, gold)
	return metrics
}

// Run evaluates a ranker over labeled queries and returns arithmetic mean metrics.
func Run(ctx context.Context, rank Ranker, qs []LabeledQuery, storeSize int) (SystemReport, error) {
	var report SystemReport
	report.StoreSize = storeSize
	if len(qs) == 0 {
		return report, nil
	}

	latencies := make([]time.Duration, 0, len(qs))
	report.Queries = make([]QueryResult, 0, len(qs))
	for _, q := range qs {
		started := time.Now()
		hits, err := rank(ctx, world.Query{Text: q.Text, Limit: q.Limit})
		latency := time.Since(started)
		if err != nil {
			return SystemReport{}, fmt.Errorf("rank query %q: %w", q.Name, err)
		}
		metrics := CalculateMetrics(hits, q.Gold)
		report.Recall += metrics.Recall
		report.Precision += metrics.Precision
		report.F1 += metrics.F1
		report.MRR += metrics.MRR
		report.NDCG += metrics.NDCG

		var tokens int
		hitIDs := make([]string, len(hits))
		for i, hit := range hits {
			hitIDs[i] = hit.ID
			tokens += estimateTokens(hit.Title + " " + hit.Text)
		}
		report.TokensPerQuery += float64(tokens)
		latencies = append(latencies, latency)
		report.Queries = append(report.Queries, QueryResult{
			Name: q.Name, Text: q.Text, Metrics: metrics, HitIDs: hitIDs,
			Tokens: tokens, Latency: latency,
		})
	}

	n := float64(len(qs))
	report.Recall /= n
	report.Precision /= n
	report.F1 /= n
	report.MRR /= n
	report.NDCG /= n
	report.TokensPerQuery /= n
	report.LatencyP50 = latencyPercentile(latencies, 0.50)
	report.LatencyP95 = latencyPercentile(latencies, 0.95)
	return report, nil
}

func ndcg(hits []world.Hit, gold map[string]bool) float64 {
	goldTotal := relevantLabelCount(gold)
	if len(hits) == 0 || goldTotal == 0 {
		return 0
	}
	seen := make(map[string]bool, len(hits))
	var dcg float64
	for i, hit := range hits {
		if gold[hit.ID] && !seen[hit.ID] {
			dcg += 1 / math.Log2(float64(i+2))
			seen[hit.ID] = true
		}
	}
	idealRelevant := min(goldTotal, len(hits))
	var ideal float64
	for i := 0; i < idealRelevant; i++ {
		ideal += 1 / math.Log2(float64(i+2))
	}
	if ideal == 0 {
		return 0
	}
	return dcg / ideal
}

func relevantLabelCount(labels map[string]bool) int {
	count := 0
	for _, relevant := range labels {
		if relevant {
			count++
		}
	}
	return count
}

func latencyPercentile(samples []time.Duration, percentile float64) time.Duration {
	if len(samples) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), samples...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	if percentile <= 0 {
		return sorted[0]
	}
	if percentile >= 1 {
		return sorted[len(sorted)-1]
	}
	rank := int(math.Ceil(percentile*float64(len(sorted)))) - 1
	return sorted[rank]
}

// estimateTokens approximates token load with whitespace fields; the estimate is
// crude, but consistent across systems, so relative comparisons remain useful.
func estimateTokens(s string) int {
	return len(strings.Fields(s))
}
