package store

import (
	"path/filepath"
	"strings"
	"testing"
)

// The dashboard polls two queries over usage_events every few seconds: the
// bucketed cost series behind /api/dashboard/state and the cost-source counts
// behind /consumption. Each reads only occurred_at, cost_usd_equivalent,
// cost_source and model, but usage_events rows also carry raw_json, so without
// a covering index every matching row costs a lookup into the wide table. On a
// cold cache that was seconds of random reads. This pins the plan: if a query
// is edited to read another column, or the index is dropped, the page goes
// back to scanning the table.
func TestHotCostQueriesUseCoveringIndex(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "plan.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	queries := map[string]string{
		"cost series (/api/dashboard/state)": `
			SELECT ((CAST(strftime('%s', occurred_at) AS INTEGER) - 0) / 900) * 900 + 0 AS bucket_unix,
				model, cost_source, COALESCE(SUM(cost_usd_equivalent), 0)
			FROM usage_events
			WHERE occurred_at >= ? AND occurred_at < ? AND cost_usd_equivalent IS NOT NULL
			GROUP BY bucket_unix, model, cost_source
			ORDER BY bucket_unix`,
		"cost-source counts (/consumption)": `
			SELECT COUNT(*),
				COALESCE(SUM(CASE WHEN cost_usd_equivalent IS NOT NULL AND cost_source = 'reported' THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN cost_usd_equivalent IS NULL THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(cost_usd_equivalent), 0)
			FROM usage_events
			WHERE occurred_at >= ? AND occurred_at <= ?`,
	}
	for name, q := range queries {
		rows, err := s.DB().Query("EXPLAIN QUERY PLAN "+q, "2026-01-01T00:00:00Z", "2026-01-02T00:00:00Z")
		if err != nil {
			t.Fatalf("%s: EXPLAIN: %v", name, err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				rows.Close()
				t.Fatalf("%s: scan: %v", name, err)
			}
			plan = append(plan, detail)
		}
		rows.Close()
		joined := strings.Join(plan, " | ")
		if !strings.Contains(joined, "USING COVERING INDEX") {
			t.Errorf("%s does not use a covering index; plan: %s", name, joined)
		}
	}
}
