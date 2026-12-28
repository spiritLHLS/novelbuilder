package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/novelbuilder/backend/internal/config"
	"github.com/novelbuilder/backend/internal/handlers"
	"github.com/novelbuilder/backend/internal/middleware"
	"github.com/novelbuilder/backend/internal/services"
	"github.com/novelbuilder/backend/internal/sessions"
	"go.uber.org/zap"
)

func runHTTPServer(
	cfg *config.Config,
	logger *zap.Logger,
	h *handlers.Handler,
	userService *services.UserService,
	sessionStore sessions.Store,
	redisEnabled bool,
) {
	r := gin.Default()
	trustedProxies := cfg.Server.TrustedProxies
	if len(trustedProxies) == 1 && trustedProxies[0] == "*" {
		trustedProxies = []string{"0.0.0.0/0", "::/0"}
	}
	if err := r.SetTrustedProxies(trustedProxies); err != nil {
		logger.Warn("failed to configure trusted proxies", zap.Error(err))
	}

	r.Use(cors.New(cors.Config{
		AllowOrigins:           cfg.Server.AllowedOrigins,
		AllowBrowserExtensions: true,
		AllowMethods:           []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowHeaders:           []string{"Origin", "Content-Type", "Authorization", "Idempotency-Key", "X-Request-Id"},
		ExposeHeaders:          []string{"Content-Length", "Content-Disposition", "X-Novel-Export-Scope", "X-Request-Id"},
		MaxAge:                 12 * time.Hour,
	}))
	r.Use(middleware.RequestID())
	r.Use(workspaceEmbeddingHeaders)
	r.Use(middleware.NormalizeAPIErrorResponses())
	r.Use(middleware.Logger(logger))
	registerSetupStatusRoute(r)

	authHandler := handlers.NewAuthHandler(
		userService,
		sessionStore,
		cfg.Auth.SessionTTLHours,
		cfg.Auth.LoginMaxAttempts,
		cfg.Auth.LoginWindowSeconds,
		cfg.Auth.LoginLockoutSeconds,
	)
	sessionTTL := time.Duration(cfg.Auth.SessionTTLHours) * time.Hour
	authMiddleware := middleware.RequireAuth(sessionStore, sessionTTL, userService.ValidateSession)
	r.POST("/api/auth/login", authHandler.Login)
	r.POST("/api/auth/logout", authHandler.Logout)
	r.GET("/api/auth/check", authMiddleware, authHandler.Check)

	h.RegisterRoutes(r, authMiddleware)
	h.RegisterDSHBridgeRoutes(r, authMiddleware)
	handlers.RegisterDocsRoutes(r, authMiddleware, version)
	r.Static("/assets", "./frontend/dist/assets")
	r.StaticFile("/favicon.ico", "./frontend/dist/favicon.ico")
	// The native DSH bundle is shipped with the platform, but its files are
	// protected by the same session boundary as the application. An anonymous
	// visitor must not be able to infer what this service is used for by simply
	// fetching a manifest or README from a public static path.
	registerHarnessRoutes(r, authMiddleware)
	r.NoRoute(func(c *gin.Context) {
		if len(c.Request.URL.Path) < 4 || c.Request.URL.Path[:4] != "/api" {
			c.File("./frontend/dist/index.html")
			return
		}
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
	})

	addr := fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.Port)
	srv := &http.Server{
		Addr:         addr,
		Handler:      r,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: httpServerWriteTimeout(cfg),
		IdleTimeout:  120 * time.Second,
	}
	go func() {
		logger.Info("starting server", zap.String("addr", addr))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Fatal("server error", zap.Error(err))
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	logger.Info("shutting down server...")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		logger.Fatal("server forced to shutdown", zap.Error(err))
	}
	logger.Info("server exited")
}

func workspaceEmbeddingHeaders(c *gin.Context) {
	if c.Request.URL.Path == "/dsh/" {
		c.Header("Content-Security-Policy", "frame-ancestors 'self' dsh-app://app")
	} else {
		c.Header("X-Frame-Options", "DENY")
	}
	c.Next()
}

var bundledHarnessFiles = map[string]struct{}{
	"manifest.json":  {},
	"background.js":  {},
	"sidepanel.html": {},
	"sidepanel.css":  {},
	"sidepanel.js":   {},
	"install.ps1":    {},
	"README.md":      {},
	"native.tgz":     {},
	"native.sha256":  {},
	"native.version": {},
}

func registerHarnessRoutes(r *gin.Engine, authMiddleware gin.HandlerFunc) {
	r.GET("/harness/deepseek/*filepath", authMiddleware, func(c *gin.Context) {
		rawPath := c.Param("filepath")
		if strings.Contains(rawPath, "..") || strings.ContainsAny(rawPath, `\\`) {
			c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
			return
		}
		name := strings.TrimPrefix(rawPath, "/")
		if _, ok := bundledHarnessFiles[name]; !ok {
			c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
			return
		}
		c.Header("Cache-Control", "private, no-store")
		if name == "native.version" {
			manifest, err := os.ReadFile(filepath.Join("harness", "deepseek", "native", "package.json"))
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "plugin version unavailable"})
				return
			}
			var metadata struct {
				Version string `json:"version"`
			}
			if err := json.Unmarshal(manifest, &metadata); err != nil || metadata.Version == "" {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "plugin version unavailable"})
				return
			}
			c.JSON(http.StatusOK, metadata)
			return
		}
		c.File(filepath.Join("harness", "deepseek", name))
	})
}

const httpServerWriteTimeoutGrace = 5 * time.Minute

func httpServerWriteTimeout(cfg *config.Config) time.Duration {
	llmTimeout := 30 * time.Minute
	if cfg != nil && cfg.LLM.HTTPTimeoutSeconds > 0 {
		llmTimeout = time.Duration(cfg.LLM.HTTPTimeoutSeconds) * time.Second
	}
	return llmTimeout + httpServerWriteTimeoutGrace
}

// registerSetupStatusRoute serves the only unauthenticated readiness probe.
// Keep this response deliberately boring: deployment profile, version,
// storage topology, component names and security policy are authenticated
// information and must not be disclosed by the public bootstrap page.
func registerSetupStatusRoute(r *gin.Engine) {
	r.GET("/api/setup/status", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})
}
