package config

import (
	"crypto/rand"
	"encoding/base64"
	"os"
	"strconv"
	"strings"
)

// Config holds only the infrastructure parameters that must be known before
// the database is available. All application-level settings (AI model config,
// quality thresholds, encryption key, etc.) are stored in the system_settings
// table and managed through the frontend UI.
type Config struct {
	App           AppConfig
	Server        ServerConfig
	Database      DatabaseConfig
	Redis         RedisConfig
	LLM           LLMConfig
	PythonSidecar PythonSidecarConfig
	TaskQueue     TaskQueueConfig
	Auth          AuthConfig
}

type AppConfig struct {
	Profile string
}

type ServerConfig struct {
	Host           string
	Port           int
	Mode           string
	AllowedOrigins []string
	TrustedProxies []string
}

type DatabaseConfig struct {
	Driver                 string
	Host                   string
	Port                   int
	User                   string
	Password               string
	DBName                 string
	SSLMode                string
	SQLitePath             string
	MaxOpenConns           int
	MaxIdleConns           int
	ConnMaxLifetimeMinutes int
}

type RedisConfig struct {
	Enabled  bool
	Addr     string
	Password string
	DB       int
}

type LLMConfig struct {
	HTTPTimeoutSeconds int
}

type PythonSidecarConfig struct {
	URL     string
	Timeout int
}

type TaskQueueConfig struct {
	Workers        int
	MaxRetries     int
	TimeoutSeconds int
}

// AuthConfig holds credentials for the built-in single-user authentication.
// Credentials can be overridden via environment variables.
type AuthConfig struct {
	Username            string
	Password            string
	PasswordGenerated   bool
	SessionTTLHours     int
	LoginMaxAttempts    int
	LoginWindowSeconds  int
	LoginLockoutSeconds int
}

func envStr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

type deploymentProfilePolicy struct {
	databaseDriver string
	redisEnabled   bool
}

// Deployment profiles describe the supported deployment topologies. Optional
// environment variables may still override an infrastructure endpoint, but
// their defaults must always match the selected architecture.
var deploymentProfiles = map[string]deploymentProfilePolicy{
	"minimal":  {databaseDriver: "sqlite", redisEnabled: false},
	"standard": {databaseDriver: "postgres", redisEnabled: true},
	"heavy":    {databaseDriver: "postgres", redisEnabled: true},
	"complete": {databaseDriver: "postgres", redisEnabled: true},
}

func deploymentProfile() string {
	profile := strings.ToLower(strings.TrimSpace(envStr("APP_PROFILE", "heavy")))
	if _, ok := deploymentProfiles[profile]; !ok {
		panic("config: APP_PROFILE must be one of minimal, standard, heavy, complete")
	}
	return profile
}

func deploymentInfrastructure(profile string) (string, bool) {
	policy := deploymentProfiles[profile]
	driver := strings.ToLower(strings.TrimSpace(envStr("DB_DRIVER", policy.databaseDriver)))
	if driver == "sqlite3" {
		driver = "sqlite"
	}
	if driver != policy.databaseDriver {
		panic("config: DB_DRIVER does not match APP_PROFILE; minimal requires sqlite and standard/heavy/complete require postgres")
	}
	redisEnabled := deploymentBool("REDIS_ENABLED", policy.redisEnabled)
	if redisEnabled != policy.redisEnabled {
		panic("config: REDIS_ENABLED does not match APP_PROFILE; minimal disables Redis and standard/heavy/complete require Redis")
	}
	return driver, redisEnabled
}

func deploymentBool(key string, def bool) bool {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	if raw == "" {
		return def
	}
	switch raw {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		panic("config: " + key + " must be a boolean")
	}
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			return i
		}
	}
	return def
}

func envIntMin(key string, def int, min int) int {
	value := envInt(key, def)
	if value < min {
		return min
	}
	return value
}

func envIntRange(key string, def int, min int, max int) int {
	value := envInt(key, def)
	if value < min {
		return min
	}
	if value > max {
		return max
	}
	return value
}

func envBool(key string, def bool) bool {
	if v := strings.ToLower(strings.TrimSpace(os.Getenv(key))); v != "" {
		switch v {
		case "1", "true", "yes", "on":
			return true
		case "0", "false", "no", "off":
			return false
		}
	}
	return def
}

func envCSV(key string, def []string) []string {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	items := strings.Split(raw, ",")
	out := make([]string, 0, len(items))
	seen := map[string]struct{}{}
	for _, item := range items {
		value := strings.TrimSpace(item)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

func adminPasswordFromEnv() (string, bool) {
	if password := os.Getenv("ADMIN_PASSWORD"); strings.TrimSpace(password) != "" {
		return password, false
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		panic("config: failed to generate temporary ADMIN_PASSWORD: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(raw), true
}

// Load reads configuration exclusively from environment variables with
// safe defaults that match the bundled single-container setup.
// No config files are read; run `docker run -e DB_HOST=... novelbuilder` to override.
func Load() *Config {
	profile := deploymentProfile()
	databaseDriver, redisEnabled := deploymentInfrastructure(profile)
	adminPassword, adminPasswordGenerated := adminPasswordFromEnv()
	return &Config{
		App: AppConfig{
			Profile: profile,
		},
		Server: ServerConfig{
			Host: envStr("SERVER_HOST", "0.0.0.0"),
			Port: envInt("SERVER_PORT", 8080),
			Mode: envStr("SERVER_MODE", "release"),
			AllowedOrigins: envCSV("ALLOWED_ORIGINS", []string{
				"http://localhost:5173",
				"http://127.0.0.1:5173",
				"http://localhost:4173",
				"http://127.0.0.1:4173",
				"http://localhost:8080",
				"http://127.0.0.1:8080",
				"http://localhost:3000",
				"http://127.0.0.1:3000",
				// The bundled Windows DeepSeek Harness has a fixed public key and
				// therefore a stable extension origin. Keeping it in the defaults
				// lets the panel connect immediately after a default deployment.
				"chrome-extension://lkgdghbijjdeofeiabiopbokealiklpa",
			}),
			TrustedProxies: envCSV("TRUSTED_PROXIES", nil),
		},
		Database: DatabaseConfig{
			Driver:                 databaseDriver,
			Host:                   envStr("DB_HOST", "127.0.0.1"),
			Port:                   envInt("DB_PORT", 5432),
			User:                   envStr("DB_USER", "novelbuilder"),
			Password:               envStr("DB_PASSWORD", ""),
			DBName:                 envStr("DB_NAME", "novelbuilder"),
			SSLMode:                envStr("DB_SSLMODE", "disable"),
			SQLitePath:             envStr("SQLITE_PATH", "/data/novelbuilder.db"),
			MaxOpenConns:           envIntMin("DB_MAX_OPEN_CONNS", 25, 20),
			MaxIdleConns:           envIntMin("DB_MAX_IDLE_CONNS", 5, 5),
			ConnMaxLifetimeMinutes: envIntRange("DB_CONN_MAX_LIFETIME_MINUTES", 60, 1, 60),
		},
		Redis: RedisConfig{
			Enabled:  redisEnabled,
			Addr:     envStr("REDIS_ADDR", "127.0.0.1:6379"),
			Password: envStr("REDIS_PASSWORD", ""),
			DB:       envInt("REDIS_DB", 0),
		},
		LLM: LLMConfig{
			// Long-form chapter requests can legitimately take several minutes, but
			// provider connections must never be allowed to hang forever.
			HTTPTimeoutSeconds: envIntRange("LLM_HTTP_TIMEOUT_SECONDS", 1800, 30, 21600),
		},
		PythonSidecar: PythonSidecarConfig{
			URL:     envStr("SIDECAR_URL", "http://127.0.0.1:8081"),
			Timeout: envIntRange("SIDECAR_TIMEOUT", 600, 30, 21600),
		},
		TaskQueue: TaskQueueConfig{
			Workers:        envInt("TASK_WORKERS", 4),
			MaxRetries:     envInt("TASK_MAX_RETRIES", 3),
			TimeoutSeconds: envIntRange("TASK_TIMEOUT_SECONDS", 604800, 60, 2592000),
		},
		Auth: AuthConfig{
			Username:            envStr("ADMIN_USERNAME", "admin"),
			Password:            adminPassword,
			PasswordGenerated:   adminPasswordGenerated,
			SessionTTLHours:     envInt("SESSION_TTL_HOURS", 24),
			LoginMaxAttempts:    envInt("LOGIN_MAX_ATTEMPTS", 5),
			LoginWindowSeconds:  envInt("LOGIN_WINDOW_SECONDS", 300),
			LoginLockoutSeconds: envInt("LOGIN_LOCKOUT_SECONDS", 900),
		},
	}
}
