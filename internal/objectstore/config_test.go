package objectstore

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func setS3Env(t *testing.T, values map[string]string) {
	t.Helper()
	for _, key := range []string{
		envEndpoint, envRegion, envBucket, envAccessKeyID, envSecretAccessKey,
		envSessionToken, envUsePathStyle, envPrefix, envRequired,
	} {
		t.Setenv(key, values[key])
	}
}

func TestFromEnvDisabled(t *testing.T) {
	setS3Env(t, nil)
	settings, err := FromEnv()
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if settings.Store != nil || settings.Prefix != "" {
		t.Fatalf("settings = %+v, want zero", settings)
	}
}

func TestFromEnvRequiredNeedsBucket(t *testing.T) {
	setS3Env(t, map[string]string{envRequired: "true"})
	_, err := FromEnv()
	if err == nil || !strings.Contains(err.Error(), envBucket) {
		t.Fatalf("error = %v, want mention of %s", err, envBucket)
	}
}

func TestFromEnvNeedsEndpoint(t *testing.T) {
	setS3Env(t, map[string]string{envBucket: "bucket"})
	_, err := FromEnv()
	if err == nil || !strings.Contains(err.Error(), envEndpoint) {
		t.Fatalf("error = %v, want mention of %s", err, envEndpoint)
	}
}

func TestFromEnvCredentialsMustBePaired(t *testing.T) {
	setS3Env(t, map[string]string{
		envBucket:      "bucket",
		envEndpoint:    "http://127.0.0.1:9000",
		envAccessKeyID: "access-key",
	})
	_, err := FromEnv()
	if err == nil || !strings.Contains(err.Error(), envSecretAccessKey) {
		t.Fatalf("access without secret error = %v", err)
	}

	setS3Env(t, map[string]string{
		envBucket:          "bucket",
		envEndpoint:        "http://127.0.0.1:9000",
		envSecretAccessKey: "secret-value",
	})
	_, err = FromEnv()
	if err == nil || !strings.Contains(err.Error(), envAccessKeyID) {
		t.Fatalf("secret without access error = %v", err)
	}

	setS3Env(t, map[string]string{
		envBucket:       "bucket",
		envEndpoint:     "http://127.0.0.1:9000",
		envSessionToken: "token-only",
	})
	_, err = FromEnv()
	if err == nil || !strings.Contains(err.Error(), envAccessKeyID) {
		t.Fatalf("token without keys error = %v", err)
	}
}

func TestFromEnvOptions(t *testing.T) {
	setS3Env(t, map[string]string{
		envBucket:          "bucket",
		envEndpoint:        "http://127.0.0.1:9000",
		envAccessKeyID:     "access-key",
		envSecretAccessKey: "secret-key",
		envSessionToken:    "session-token",
		envPrefix:          " loopforge/ ",
	})
	settings, err := FromEnv()
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if settings.Prefix != "loopforge" {
		t.Fatalf("Prefix = %q, want loopforge", settings.Prefix)
	}
	store, ok := settings.Store.(*S3Store)
	if !ok {
		t.Fatalf("Store = %T, want *S3Store", settings.Store)
	}
	if !store.usePathStyle {
		t.Fatal("path-style should default to true when endpoint is set")
	}
	if store.client.Options().Region != "us-east-1" {
		t.Fatalf("Region = %q, want us-east-1", store.client.Options().Region)
	}
	creds, err := store.client.Options().Credentials.Retrieve(context.Background())
	if err != nil {
		t.Fatalf("Retrieve credentials: %v", err)
	}
	if creds.AccessKeyID != "access-key" || creds.SecretAccessKey != "secret-key" || creds.SessionToken != "session-token" {
		t.Fatalf("credentials = %+v", creds)
	}

	setS3Env(t, map[string]string{
		envBucket:       "bucket",
		envEndpoint:     "http://127.0.0.1:9000",
		envRegion:       "cn-north-1",
		envUsePathStyle: "false",
	})
	settings, err = FromEnv()
	if err != nil {
		t.Fatalf("FromEnv explicit: %v", err)
	}
	store = settings.Store.(*S3Store)
	if store.usePathStyle {
		t.Fatal("path-style should honor explicit false")
	}
	if store.client.Options().Region != "cn-north-1" {
		t.Fatalf("Region = %q, want cn-north-1", store.client.Options().Region)
	}
}

func TestFromEnvDefaultsEmptyPrefix(t *testing.T) {
	for name, raw := range map[string]string{"空": "", "空白": "   "} {
		t.Run(name, func(t *testing.T) {
			setS3Env(t, map[string]string{
				envBucket:   "bucket",
				envEndpoint: "http://127.0.0.1:9000",
				envPrefix:   raw,
			})
			settings, err := FromEnv()
			if err != nil {
				t.Fatalf("FromEnv: %v", err)
			}
			if settings.Prefix != "loopforge" {
				t.Fatalf("Prefix = %q, want loopforge", settings.Prefix)
			}
		})
	}
}

func TestFromEnvPreservesExplicitPrefix(t *testing.T) {
	setS3Env(t, map[string]string{
		envBucket:   "bucket",
		envEndpoint: "http://127.0.0.1:9000",
		envPrefix:   " custom/prefix/ ",
	})
	settings, err := FromEnv()
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if settings.Prefix != "custom/prefix" {
		t.Fatalf("Prefix = %q, want custom/prefix", settings.Prefix)
	}
}

func TestFromEnvRejectsInvalidPrefix(t *testing.T) {
	for _, prefix := range []string{"../evil", "/absolute", "a/../b", "a//b"} {
		setS3Env(t, map[string]string{
			envBucket:   "bucket",
			envEndpoint: "http://127.0.0.1:9000",
			envPrefix:   prefix,
		})
		if _, err := FromEnv(); err == nil {
			t.Fatalf("prefix %q accepted", prefix)
		}
	}
}

func TestFromEnvRejectsInvalidBooleans(t *testing.T) {
	setS3Env(t, map[string]string{envRequired: "maybe"})
	if _, err := FromEnv(); err == nil || !strings.Contains(err.Error(), envRequired) {
		t.Fatalf("required error = %v", err)
	}
	setS3Env(t, map[string]string{
		envBucket:       "bucket",
		envEndpoint:     "http://127.0.0.1:9000",
		envUsePathStyle: "maybe",
	})
	if _, err := FromEnv(); err == nil || !strings.Contains(err.Error(), envUsePathStyle) {
		t.Fatalf("use-path-style error = %v", err)
	}
}

func TestFromEnvErrorsDoNotLeakSecrets(t *testing.T) {
	const secret = "super-secret-value"
	setS3Env(t, map[string]string{
		envBucket:          "bucket",
		envAccessKeyID:     "access-key",
		envSecretAccessKey: secret,
	})
	_, err := FromEnv()
	if err == nil {
		t.Fatal("expected missing endpoint error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaks secret: %v", err)
	}
}

func TestConfigureFromEnvDisabled(t *testing.T) {
	setS3Env(t, nil)
	Configure(Settings{Store: NewMemoryStore(), Prefix: "stale"})
	t.Cleanup(func() { Configure(Settings{}) })
	if err := ConfigureFromEnv(context.Background()); err != nil {
		t.Fatalf("ConfigureFromEnv: %v", err)
	}
	if Enabled() || Current() != nil {
		t.Fatal("object store should stay disabled")
	}
}

func TestConfigureFromEnvRequiredReportsMissingKeys(t *testing.T) {
	const secret = "test-only-secret-value"
	Configure(Settings{})
	t.Cleanup(func() { Configure(Settings{}) })

	setS3Env(t, map[string]string{
		envRequired:        "true",
		envSecretAccessKey: secret,
	})
	err := ConfigureFromEnv(context.Background())
	if err == nil || !strings.Contains(err.Error(), envBucket) {
		t.Fatalf("missing bucket error = %v, want mention of %s", err, envBucket)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaks secret: %v", err)
	}

	setS3Env(t, map[string]string{
		envRequired:        "true",
		envBucket:          "bucket",
		envSecretAccessKey: secret,
	})
	err = ConfigureFromEnv(context.Background())
	if err == nil || !strings.Contains(err.Error(), envEndpoint) {
		t.Fatalf("missing endpoint error = %v, want mention of %s", err, envEndpoint)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaks secret: %v", err)
	}
	if Enabled() {
		t.Fatal("store enabled after failed configuration")
	}
}

func TestConfigureFromEnvPingFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	const secret = "s3-secret-value"
	setS3Env(t, map[string]string{
		envBucket:          "test-bucket",
		envEndpoint:        srv.URL,
		envAccessKeyID:     "access-key",
		envSecretAccessKey: secret,
	})
	Configure(Settings{})
	t.Cleanup(func() { Configure(Settings{}) })

	err := ConfigureFromEnv(context.Background())
	if err == nil {
		t.Fatal("ConfigureFromEnv succeeded against failing endpoint")
	}
	if !strings.Contains(err.Error(), "test-bucket") {
		t.Fatalf("error should mention bucket: %v", err)
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "access-key") {
		t.Fatalf("error leaks credentials: %v", err)
	}
	if Enabled() {
		t.Fatal("store enabled after failed ping")
	}
}
