package main

import (
	"context"
	"fmt"
	"strings"

	"agentflow/internal/repo"
)

// migrateReport 汇总一次扫描/迁移/校验的结果。
type migrateReport struct {
	name         string
	Scanned      int
	Planned      int
	Migrated     int
	Skipped      int
	Failed       int
	Verified     int
	Unmigrated   int
	Missing      int
	Inconsistent int
	problems     []string
	domains      []migrateReport
}

func (r *migrateReport) skip(path, reason string) {
	r.Skipped++
	r.problems = append(r.problems, fmt.Sprintf("skip %s: %s", path, reason))
}

func (r *migrateReport) fail(path, reason string) {
	r.Failed++
	r.problems = append(r.problems, fmt.Sprintf("fail %s: %s", path, reason))
}

func (r *migrateReport) problem(message string) {
	r.problems = append(r.problems, message)
}

func (r migrateReport) summary(dryRun, verify bool) string {
	var b strings.Builder
	if len(r.domains) == 0 {
		b.WriteString(r.line(dryRun, verify))
		return b.String()
	}
	for _, domain := range r.domains {
		b.WriteString(domain.line(dryRun, verify))
	}
	return b.String()
}

func (r migrateReport) line(dryRun, verify bool) string {
	name := r.name
	if name == "" {
		name = "assistant"
	}
	switch {
	case verify:
		return fmt.Sprintf("%s verify: scanned=%d verified=%d unmigrated=%d missing=%d inconsistent=%d skipped=%d failed=%d\n",
			name, r.Scanned, r.Verified, r.Unmigrated, r.Missing, r.Inconsistent, r.Skipped, r.Failed)
	case dryRun:
		return fmt.Sprintf("%s dry-run: scanned=%d planned=%d skipped=%d\n",
			name, r.Scanned, r.Planned, r.Skipped)
	default:
		return fmt.Sprintf("%s migrate: scanned=%d migrated=%d skipped=%d failed=%d\n",
			name, r.Scanned, r.Migrated, r.Skipped, r.Failed)
	}
}

// migrate 保留 ticket 09 的助手迁移入口（测试使用），只处理 assistant。
func migrate(ctx context.Context, st *repo.Store, assistantDir string, dryRun, verify bool) (migrateReport, error) {
	return migrateSelected(ctx, st, migrateOptions{
		AssistantDir: assistantDir,
		DryRun:       dryRun,
		Verify:       verify,
		BatchSize:    200,
		Only:         map[string]bool{"assistant": true},
	})
}
