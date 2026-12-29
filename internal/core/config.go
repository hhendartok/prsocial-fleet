package core

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// BootstrapConfig holds startup environment settings (immutable secrets & bind addresses).
type BootstrapConfig struct {
	EnvFile               string
	DBPath                string
	WebListenAddr         string
	DashboardAdminUser    string
	DashboardAdminPass    string
	VaultMasterKeyRaw     string
	InitialPRSocialURL    string
	InitialPRSocialToken  string
	InitialWorkerMode     string // mock | live
	InitialAutoStart      bool
	InitialMaxConcurrency int
	InitialBatchSize      int
	InitialMinDelaySec    int
	LogLevel              string
}

// LoadBootstrapConfig loads key=value pairs from .env (if present) without overriding existing OS env vars.
func LoadBootstrapConfig(envPath string) (*BootstrapConfig, error) {
	if envPath != "" {
		_ = loadDotEnvFile(envPath)
	}

	cfg := &BootstrapConfig{
		EnvFile:               envPath,
		DBPath:                envOrDefault("DB_PATH", "/root/projects/prsocial-fleet/data/prsocial-fleet.db"),
		WebListenAddr:         envOrDefault("WEB_LISTEN_ADDR", "127.0.0.1:8090"),
		DashboardAdminUser:    envOrDefault("DASHBOARD_ADMIN_USER", "admin"),
		DashboardAdminPass:    os.Getenv("DASHBOARD_ADMIN_PASSWORD"),
		VaultMasterKeyRaw:     os.Getenv("VAULT_MASTER_KEY"),
		InitialPRSocialURL:    envOrDefault("PRSOCIAL_BASE_URL", "https://api.pr.social/api/v1"),
		InitialPRSocialToken:  strings.TrimSpace(os.Getenv("PRSOCIAL_API_TOKEN")),
		InitialWorkerMode:     strings.ToLower(envOrDefault("WORKER_MODE", "mock")),
		InitialAutoStart:      envBool("WORKER_AUTO_START", false),
		InitialMaxConcurrency: envInt("WORKER_MAX_CONCURRENCY", 10),
		InitialBatchSize:      envInt("WORKER_BATCH_SIZE", 50),
		InitialMinDelaySec:    envInt("WORKER_MIN_ACTION_DELAY_SEC", 18),
		LogLevel:              strings.ToLower(envOrDefault("LOG_LEVEL", "info")),
	}

	if cfg.InitialWorkerMode != "mock" && cfg.InitialWorkerMode != "live" {
		cfg.InitialWorkerMode = "mock"
	}
	if _, err := ParseMasterKey(cfg.VaultMasterKeyRaw); err != nil {
		return nil, fmt.Errorf("invalid VAULT_MASTER_KEY: %w", err)
	}
	if strings.TrimSpace(cfg.DashboardAdminPass) == "" {
		return nil, fmt.Errorf("DASHBOARD_ADMIN_PASSWORD must be set in environment or .env")
	}
	return cfg, nil
}

func loadDotEnvFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:idx])
		val := strings.TrimSpace(line[idx+1:])
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, val)
		}
	}
	return scanner.Err()
}

func envOrDefault(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func envBool(key string, def bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}
