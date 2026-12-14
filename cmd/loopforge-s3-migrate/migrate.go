package main

import (
	"context"
	"fmt"

	"agentflow/internal/repo"
)

// migrateReport 汇总一次扫描/迁移/校验的结果。
type migrateReport struct {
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
	switch {
	case verify:
		return fmt.Sprintf("assistant verify: scanned=%d verified=%d unmigrated=%d missing=%d inconsistent=%d skipped=%d failed=%d\n",
			r.Scanned, r.Verified, r.Unmigrated, r.Missing, r.Inconsistent, r.Skipped, r.Failed)
	case dryRun:
		return fmt.Sprintf("assistant dry-run: scanned=%d planned=%d skipped=%d\n",
			r.Scanned, r.Planned, r.Skipped)
	default:
		return fmt.Sprintf("assistant migrate: scanned=%d migrated=%d skipped=%d failed=%d\n",
			r.Scanned, r.Migrated, r.Skipped, r.Failed)
	}
}

// migrate 执行历史附件迁移；单条失败不中断，最终以汇总错误返回。
func migrate(ctx context.Context, st *repo.Store, assistantDir string, dryRun, verify bool) (migrateReport, error) {
	if verify {
		// --verify 只读且优先于 --dry-run。
		dryRun = false
	}
	report, err := migrateAssistant(ctx, st, assistantDir, dryRun, verify)
	if err != nil {
		return report, err
	}
	switch {
	case verify:
		if report.Failed > 0 || report.Missing > 0 || report.Inconsistent > 0 {
			return report, fmt.Errorf("assistant verify: %d failed, %d missing, %d inconsistent",
				report.Failed, report.Missing, report.Inconsistent)
		}
	case report.Failed > 0:
		return report, fmt.Errorf("assistant migration: %d attachment(s) failed", report.Failed)
	}
	return report, nil
}
