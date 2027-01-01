package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcuadros/go-defaults"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestGenerateDefaultConfigFile(t *testing.T) {
	dir := t.TempDir()
	if err := generateDefaultConfigFile(dir); err != nil {
		t.Fatalf("generateDefaultConfigFile: %v", err)
	}

	content, err := os.ReadFile(filepath.Join(dir, "selfhosted.yaml"))
	if err != nil {
		t.Fatalf("read generated config: %v", err)
	}
	if strings.Contains(string(content), placeholderJWTSecret) {
		t.Fatal("generated config still contains the placeholder JWT secret")
	}

	v := viper.New()
	v.SetConfigFile(filepath.Join(dir, "selfhosted.yaml"))
	if err := v.ReadInConfig(); err != nil {
		t.Fatalf("parse generated config: %v", err)
	}
	var cfg Config
	if err := v.Unmarshal(&cfg); err != nil {
		t.Fatalf("unmarshal generated config: %v", err)
	}
	if err := validateJWTSecret(cfg.Jwt.Secret); err != nil {
		t.Fatalf("generated JWT secret is invalid: %v", err)
	}
	if !cfg.Server.ServeFrontend {
		t.Error("expected serve_frontend to be true")
	}
	if cfg.MCP.Enabled {
		t.Error("expected the MCP server to be off by default")
	}
}

func TestSanitizeBasePath(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"", "", true},
		{"/", "", true},
		{"/donetick", "/donetick", true},
		{"/donetick/", "/donetick", true},
		{"/api/hassio_ingress/Ab3_x-Yz9", "/api/hassio_ingress/Ab3_x-Yz9", true},
		{"/a/b.c/d~e", "/a/b.c/d~e", true},
		{" ", "", false},                   // whitespace only
		{" /donetick", "", false},          // leading space
		{"/donetick ", "", false},          // trailing space
		{"/x y", "", false},                // space inside
		{"donetick", "", false},            // must be absolute
		{"//evil.example.com", "", false},  // protocol-relative URL
		{"/a//b", "", false},               // empty segment
		{"/a/../b", "", false},             // traversal
		{"/a/./b", "", false},              // dot segment
		{"/..", "", false},                 // traversal
		{`/x"><script>`, "", false},        // HTML injection
		{"/x</script><script>", "", false}, // script break-out
		{"/x?y=1", "", false},              // query
		{"/x#y", "", false},                // fragment
		{"https://evil.example.com", "", false},
	}
	for _, c := range cases {
		got, ok := SanitizeBasePath(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("SanitizeBasePath(%q) = (%q, %v), want (%q, %v)", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestValidHeaderName(t *testing.T) {
	cases := []struct {
		in string
		ok bool
	}{
		{"", true},                   // not configured
		{"X-Ingress-Path", true},     // Home Assistant
		{"x-forwarded-prefix", true}, // header names are case-insensitive
		{"Prefix", true},             // no "X-" required
		{" ", false},                 // whitespace only
		{" X-Ingress-Path", false},   // leading space
		{"X-Ingress-Path ", false},   // trailing space
		{"X Ingress", false},         // space inside
		{"X-Path:", false},           // pasted with a colon
		{"X-Path\r\nEvil", false},    // header injection via Vary
		{"X--Path", false},           // double hyphen
		{"X-Path-", false},           // trailing hyphen
		{"-X-Path", false},           // leading hyphen
		{"1-Path", false},            // must start with a letter
		{"X_Path", false},            // underscore (nginx drops these by default)
		{"X.Path", false},            // dot
		{"X-Päth", false},            // non-ASCII
		{"X-" + strings.Repeat("A", 62), true},
		{"X-" + strings.Repeat("A", 63), false}, // over 64 chars
	}
	for _, c := range cases {
		if ok := ValidHeaderName(c.in); ok != c.ok {
			t.Errorf("ValidHeaderName(%q) = %v, want %v", c.in, ok, c.ok)
		}
	}
}

func TestValidateBasePathConfig(t *testing.T) {
	s := ServerConfig{BasePath: "/donetick/", BasePathHeader: "X-Ingress-Path"}
	if err := validateBasePathConfig(&s); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s.BasePath != "/donetick" {
		t.Errorf("BasePath not normalised: %q", s.BasePath)
	}

	if err := validateBasePathConfig(&ServerConfig{BasePath: "/done tick"}); err == nil {
		t.Error("expected error for invalid base_path")
	}
	if err := validateBasePathConfig(&ServerConfig{BasePathHeader: "X Ingress"}); err == nil {
		t.Error("expected error for invalid base_path_header")
	}
}

func setupSelfHosted(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv("DT_ENV", "selfhosted")
	t.Setenv("DT_JWT_SECRET", "")
	t.Setenv("DT_SQLITE_PATH", "/donetick-data/donetick.db")
	t.Setenv("TZ", "UTC")
	local := time.Local
	t.Cleanup(func() { time.Local = local })
}

func TestSelfHostedFirstRun(t *testing.T) {
	setupSelfHosted(t)
	cfg := LoadConfig()
	require.Equal(t, "sqlite", cfg.Database.Type)
	require.True(t, cfg.Database.Migration)
	require.True(t, cfg.Server.ServeFrontend)
	require.Equal(t, "local", cfg.Storage.StorageType)
	require.Equal(t, "/donetick-data/uploads", cfg.Storage.BasePath)
	require.EqualValues(t, 10<<20, cfg.Storage.MaxFileSize)
	require.FileExists(t, "config/selfhosted.yaml")
	require.Equal(t, cfg.Jwt.Secret, LoadConfig().Jwt.Secret)
}

func TestSelfHostedEnvOnly(t *testing.T) {
	setupSelfHosted(t)
	secret, err := generateSecureSecret()
	require.NoError(t, err)
	t.Setenv("DT_JWT_SECRET", secret)
	t.Setenv("DT_DATABASE_TYPE", "postgres")
	t.Setenv("DT_DATABASE_HOST", "postgres")
	t.Setenv("DT_DATABASE_USER", "donetick")
	t.Setenv("DT_DATABASE_PASSWORD", "db-password")
	t.Setenv("DT_DATABASE_NAME", "tasks")
	t.Setenv("DT_SERVER_BASE_PATH", "/tasks/")
	t.Setenv("DT_BRIDGE_INSTANCE_TOKEN", "test-token")

	cfg := LoadConfig()
	require.NoDirExists(t, "config")
	require.Equal(t, secret, cfg.Jwt.Secret)
	require.Equal(t, DatabaseConfig{
		Type: "postgres", Host: "postgres", Port: 5432, User: "donetick",
		Password: "db-password", Name: "tasks", Migration: true,
	}, cfg.Database)
	require.True(t, cfg.Server.ServeFrontend)
	require.Equal(t, "/tasks", cfg.Server.BasePath)
	require.Contains(t, cfg.Server.CorsAllowOrigins, "capacitor://localhost")
	require.Equal(t, "test-token", cfg.Bridge.InstanceToken)
	require.Equal(t, "local", cfg.Storage.StorageType)
	require.Equal(t, "/donetick-data/uploads", cfg.Storage.BasePath)

	t.Setenv("DT_STORAGE_STORAGE_TYPE", "s3")
	t.Setenv("DT_STORAGE_BUCKET_NAME", "photos")
	t.Setenv("DT_STORAGE_BASE_PATH", "tasks")
	t.Setenv("DT_STORAGE_MAX_FILE_SIZE", "2345678")
	t.Setenv("DT_DATABASE_MIGRATION", "false")
	cfg = LoadConfig()
	require.False(t, cfg.Database.Migration)
	require.Equal(t, "s3", cfg.Storage.StorageType)
	require.Equal(t, "photos", cfg.Storage.BucketName)
	require.Equal(t, "tasks", cfg.Storage.BasePath)
	require.EqualValues(t, 2345678, cfg.Storage.MaxFileSize)
}

func TestSelfHostedExistingConfig(t *testing.T) {
	setupSelfHosted(t)
	require.NoError(t, os.Mkdir("config", 0700))
	const yaml = `database:
  migration: false
storage:
  bucket_name: old-bucket
server:
  serve_frontend: false
`
	require.NoError(t, os.WriteFile("config/selfhosted.yaml", []byte(yaml), 0600))
	secret, err := generateSecureSecret()
	require.NoError(t, err)
	t.Setenv("DT_JWT_SECRET", secret)
	cfg := LoadConfig()
	require.False(t, cfg.Database.Migration)
	require.False(t, cfg.Server.ServeFrontend)
	require.NotEqual(t, "local", cfg.Storage.StorageType)
	require.Equal(t, "old-bucket", cfg.Storage.BucketName)
	require.Empty(t, cfg.Storage.BasePath)
	require.Positive(t, cfg.Storage.MaxFileSize)

	t.Setenv("DT_STORAGE_STORAGE_TYPE", "local")
	t.Setenv("DT_STORAGE_BASE_PATH", "/mnt/photos")
	t.Setenv("DT_SERVER_BASE_PATH_HEADER", "X-Ingress-Path")
	cfg = LoadConfig()
	require.Equal(t, "local", cfg.Storage.StorageType)
	require.Equal(t, "/mnt/photos", cfg.Storage.BasePath)
	require.Equal(t, "X-Ingress-Path", cfg.Server.BasePathHeader)
	content, err := os.ReadFile("config/selfhosted.yaml")
	require.NoError(t, err)
	require.Equal(t, yaml, string(content))
}

func TestSelfHostedExplicitLocalStorageKeepsWorkingDirectory(t *testing.T) {
	setupSelfHosted(t)
	secret, err := generateSecureSecret()
	require.NoError(t, err)
	t.Setenv("DT_JWT_SECRET", secret)
	t.Setenv("DT_STORAGE_BASE_PATH", "")
	require.NoError(t, os.Mkdir("config", 0700))
	require.NoError(t, os.WriteFile("config/selfhosted.yaml", []byte("storage:\n  storage_type: local\n"), 0600))

	cfg := LoadConfig()
	require.Equal(t, "local", cfg.Storage.StorageType)
	require.Empty(t, cfg.Storage.BasePath)
}

// TestServerInsecureCookies checks that server.insecure_cookies defaults to
// false, can be turned on from YAML or from DT_SERVER_INSECURE_COOKIES, and is
// not flipped back by defaults.SetDefaults. The viper setup mirrors LoadConfig.
func TestServerInsecureCookies(t *testing.T) {
	load := func(t *testing.T, yaml string) Config {
		t.Helper()
		v := viper.NewWithOptions(viper.ExperimentalBindStruct())
		v.SetEnvPrefix("DT")
		v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
		v.SetConfigType("yaml")
		if err := v.ReadConfig(strings.NewReader(yaml)); err != nil {
			t.Fatalf("read config: %v", err)
		}
		v.AutomaticEnv()
		var cfg Config
		if err := v.Unmarshal(&cfg); err != nil {
			t.Fatalf("unmarshal config: %v", err)
		}
		defaults.SetDefaults(&cfg)
		return cfg
	}

	if load(t, selfhostedConfigTemplate).Server.InsecureCookies {
		t.Error("expected insecure_cookies to default to false")
	}
	if !load(t, "server:\n  insecure_cookies: true\n").Server.InsecureCookies {
		t.Error("expected server.insecure_cookies: true to be honored")
	}

	t.Setenv("DT_SERVER_INSECURE_COOKIES", "true")
	if !load(t, selfhostedConfigTemplate).Server.InsecureCookies {
		t.Error("expected DT_SERVER_INSECURE_COOKIES=true to be honored")
	}
}
