package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"agentflow/internal/attachmentstore"
	"agentflow/internal/objectstore"
	"agentflow/internal/repo"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "loopforge-s3-migrate: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	flags := flag.NewFlagSet("loopforge-s3-migrate", flag.ContinueOnError)
	dsn := flags.String("mysql-dsn", os.Getenv("AGENTFLOW_MYSQL_DSN"), "MySQL DSN，默认取 AGENTFLOW_MYSQL_DSN")
	dryRun := flags.Bool("dry-run", false, "只统计并打印迁移计划，不写 DB/S3")
	verify := flags.Bool("verify", false, "只读校验已迁移对象，不写 DB/S3")
	only := flags.String("only", "", "要迁移的领域，逗号分隔：assistant,skills,mcp,artifacts,previews,issues；默认全部")
	batchSize := flags.Int("batch-size", 200, "每个领域的批大小（DB 领域）")
	assistantDir := flags.String("assistant-dir", defaultAssistantDir(), "助手会话数据目录")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("未知参数: %s", strings.Join(flags.Args(), " "))
	}
	if *batchSize <= 0 {
		return errors.New("--batch-size 必须为正数")
	}
	selected, err := parseOnly(*only)
	if err != nil {
		return err
	}

	pingCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err = objectstore.ConfigureFromEnv(pingCtx)
	cancel()
	if err != nil {
		return err
	}
	if !objectstore.Enabled() {
		return errors.New("对象存储未配置：需要设置 AGENTFLOW_S3_BUCKET 等 AGENTFLOW_S3_* 变量")
	}

	st, err := repo.Open(*dsn)
	if err != nil {
		return err
	}
	defer st.Close()
	attachmentstore.Configure(st)

	report, err := migrateSelected(context.Background(), st, migrateOptions{
		AssistantDir: *assistantDir,
		DryRun:       *dryRun,
		Verify:       *verify,
		BatchSize:    *batchSize,
		Only:         selected,
	})
	fmt.Print(report.summary(*dryRun, *verify))
	for _, problem := range report.problems {
		fmt.Println(problem)
	}
	return err
}

func defaultAssistantDir() string {
	if override := strings.TrimSpace(os.Getenv("AGENTFLOW_ASSISTANT_SESSION_DIR")); override != "" {
		return override
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		home = os.TempDir()
	}
	return filepath.Join(home, ".agentflow", "assistant")
}
