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
	only := flags.String("only", "", "要迁移的领域，逗号分隔；当前仅支持 assistant")
	batchSize := flags.Int("batch-size", 200, "每个领域的批大小")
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
	if err := validateOnly(*only); err != nil {
		return err
	}

	pingCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := objectstore.ConfigureFromEnv(pingCtx)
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

	report, err := migrate(context.Background(), st, *assistantDir, *dryRun, *verify)
	fmt.Print(report.summary(*dryRun, *verify))
	for _, problem := range report.problems {
		fmt.Println(problem)
	}
	return err
}

// validateOnly 校验 --only；本票只实现 assistant，其余领域报告未实现。
func validateOnly(raw string) error {
	for _, part := range strings.Split(raw, ",") {
		domain := strings.TrimSpace(part)
		if domain == "" || domain == "assistant" {
			continue
		}
		return fmt.Errorf("--only %q not implemented", domain)
	}
	return nil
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
