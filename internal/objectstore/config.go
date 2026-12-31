package objectstore

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
)

const (
	envEndpoint        = "AGENTFLOW_S3_ENDPOINT"
	envRegion          = "AGENTFLOW_S3_REGION"
	envBucket          = "AGENTFLOW_S3_BUCKET"
	envAccessKeyID     = "AGENTFLOW_S3_ACCESS_KEY_ID"
	envSecretAccessKey = "AGENTFLOW_S3_SECRET_ACCESS_KEY"
	envSessionToken    = "AGENTFLOW_S3_SESSION_TOKEN"
	envUsePathStyle    = "AGENTFLOW_S3_USE_PATH_STYLE"
	envPrefix          = "AGENTFLOW_S3_PREFIX"
	envRequired        = "AGENTFLOW_S3_REQUIRED"
	// defaultPrefix 是未设置 AGENTFLOW_S3_PREFIX 或仅填空白时的默认前缀。
	defaultPrefix = "loopforge/"
)

// FromEnv 解析 AGENTFLOW_S3_*；bucket 为空且非必需时返回未启用的零值。
func FromEnv() (Settings, error) {
	required, err := envBool(envRequired, false)
	if err != nil {
		return Settings{}, err
	}
	bucket := strings.TrimSpace(os.Getenv(envBucket))
	if bucket == "" {
		if required {
			return Settings{}, fmt.Errorf("objectstore: %s is required when %s=true", envBucket, envRequired)
		}
		return Settings{}, nil
	}
	endpoint := strings.TrimSpace(os.Getenv(envEndpoint))
	if endpoint == "" {
		return Settings{}, fmt.Errorf("objectstore: %s is required when %s is set", envEndpoint, envBucket)
	}

	region := strings.TrimSpace(os.Getenv(envRegion))
	if region == "" {
		region = "us-east-1"
	}
	accessKeyID := strings.TrimSpace(os.Getenv(envAccessKeyID))
	secretAccessKey := strings.TrimSpace(os.Getenv(envSecretAccessKey))
	sessionToken := strings.TrimSpace(os.Getenv(envSessionToken))
	switch {
	case accessKeyID == "" && secretAccessKey == "":
		if sessionToken != "" {
			return Settings{}, fmt.Errorf("objectstore: %s and %s are required when %s is set", envAccessKeyID, envSecretAccessKey, envSessionToken)
		}
	case accessKeyID == "":
		return Settings{}, fmt.Errorf("objectstore: %s is required when %s is set", envAccessKeyID, envSecretAccessKey)
	case secretAccessKey == "":
		return Settings{}, fmt.Errorf("objectstore: %s is required when %s is set", envSecretAccessKey, envAccessKeyID)
	}

	usePathStyle, err := envBool(envUsePathStyle, true)
	if err != nil {
		return Settings{}, err
	}
	rawPrefix := strings.TrimSpace(os.Getenv(envPrefix))
	if rawPrefix == "" {
		rawPrefix = defaultPrefix
	}
	prefix, err := normalizePrefix(rawPrefix)
	if err != nil {
		return Settings{}, err
	}
	store, err := newS3Store(context.Background(), s3Options{
		Bucket:          bucket,
		Region:          region,
		Endpoint:        endpoint,
		AccessKeyID:     accessKeyID,
		SecretAccessKey: secretAccessKey,
		SessionToken:    sessionToken,
		UsePathStyle:    usePathStyle,
	})
	if err != nil {
		return Settings{}, err
	}
	return Settings{Store: store, Prefix: prefix}, nil
}

// ConfigureFromEnv 解析环境变量并 Ping 存储；ctx 由调用方限制超时（启动时 5 秒）。
func ConfigureFromEnv(ctx context.Context) error {
	settings, err := FromEnv()
	if err != nil {
		return err
	}
	if settings.Store != nil {
		if err := settings.Store.Ping(ctx); err != nil {
			return fmt.Errorf("objectstore: ping bucket %q at %q: %w",
				strings.TrimSpace(os.Getenv(envBucket)),
				strings.TrimSpace(os.Getenv(envEndpoint)),
				err,
			)
		}
	}
	Configure(settings)
	return nil
}

func envBool(key string, fallback bool) (bool, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("objectstore: invalid %s %q: must be true or false", key, raw)
	}
	return value, nil
}
