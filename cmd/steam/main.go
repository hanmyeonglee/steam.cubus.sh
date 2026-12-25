package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/net/netutil"

	"steam.cubus.sh/internal/admin"
	"steam.cubus.sh/internal/auth"
	"steam.cubus.sh/internal/config"
	"steam.cubus.sh/internal/crawler"
	"steam.cubus.sh/internal/db"
	"steam.cubus.sh/internal/embedder"
	"steam.cubus.sh/internal/gpuclient"
	"steam.cubus.sh/internal/mcp"
	"steam.cubus.sh/internal/media"
	"steam.cubus.sh/internal/search"
	"steam.cubus.sh/internal/web"
)

const (
	defaultMaxPublicConns = 256
	defaultMaxAdminConns  = 16
)

func runHealthcheck() int {
	port := config.DefaultPublicPort
	if raw := os.Getenv("PUBLIC_PORT"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 1 && v <= 65535 {
			port = v
		}
	}
	client := &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			Proxy: nil,
		},
	}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port))
	if err != nil {
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

func main() {
	healthcheckFlag := flag.Bool("healthcheck", false, "check local /healthz endpoint and exit")
	flag.Parse()
	if *healthcheckFlag {
		os.Exit(runHealthcheck())
	}

	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))

	cfg, err := config.LoadFromEnv()
	if err != nil {
		slog.Error("configuration error", "err", err)
		os.Exit(1)
	}
	for _, secretKey := range []string{"STEAM_WEB_API_KEY", "ADMIN_API_TOKEN", "MCP_BEARER_TOKEN", "DATABASE_URL"} {
		_ = os.Unsetenv(secretKey)
	}

	adminCfg, err := admin.LoadConfig(cfg)
	if err != nil {
		slog.Error("admin configuration error", "err", err)
		os.Exit(1)
	}

	gpuClient, err := gpuclient.NewClient(
		cfg.GPUWorkerURL,
		cfg.GPUWorkerTimeout,
		gpuclient.WithModels(cfg.TextModel, cfg.VisualModel, cfg.AudioModel),
	)
	if err != nil {
		slog.Error("gpu-worker client configuration error", "err", err)
		os.Exit(1)
	}
	if !gpuClient.Available() {
		slog.Warn("GPU_WORKER_URL is unset; running in degraded mode (crawl & FTS/filter search active, vector channels report gpu_worker_unavailable)")
	}

	rootCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()

	database, err := db.Open(rootCtx, cfg, true)
	if err != nil {
		slog.Error("database startup failed", "err", err)
		os.Exit(1)
	}
	defer database.Close()

	mediaFetcher := media.NewFetcher(
		cfg.MediaTimeout,
		media.WithMaxBytes(cfg.MediaMaxBytes),
		media.WithUserAgent(cfg.SteamUserAgent),
	)
	steamClient := crawler.NewSteamClient(cfg, database.Record429Event)
	crawlerWorker := crawler.NewWorker(crawler.NewPGStore(database), steamClient, cfg)
	embedderWorker := embedder.NewWorker(embedder.NewPGStore(database), gpuClient, mediaFetcher, cfg)
	searchService := search.NewService(database, gpuClient)

	var (
		oauthServer         *auth.OAuthServer
		sessionMgr          *auth.SessionManager
		passwordHasher      *auth.PasswordHasher
		oauthVerifier       func(context.Context, string) (bool, error)
		resourceMetadataURL string
	)
	if !cfg.MCPAllowAnonymous {
		oauthServer = auth.NewOAuthServer(database, cfg.PublicBaseURL)
		sessionMgr = auth.NewSessionManager(database, strings.HasPrefix(strings.ToLower(cfg.PublicBaseURL), "https://"))
		passwordHasher = auth.NewPasswordHasher(4)
		oauthVerifier = oauthServer.VerifyAccessToken
		resourceMetadataURL = oauthServer.ResourceMetadataURL()
	}

	mcpBearerToken := cfg.MCPBearerToken
	if cfg.MCPAllowAnonymous && mcpBearerToken != "" {
		slog.Warn("MCP_ALLOW_ANONYMOUS=true overrides MCP_BEARER_TOKEN; /mcp is publicly accessible without authentication")
		mcpBearerToken = ""
	}

	mcpLimiter := mcp.NewGlobalCostLimiter(float64(cfg.MCPGlobalRatePS), cfg.MCPGlobalBurst, nil)
	mcpHandler, err := mcp.NewHandler(mcp.Deps{
		SearchEngine:        searchService,
		BearerToken:         mcpBearerToken,
		OAuthVerifier:       oauthVerifier,
		ResourceMetadataURL: resourceMetadataURL,
		PublicBaseURL:       cfg.PublicBaseURL,
		AllowAnonymous:      cfg.MCPAllowAnonymous,
		GlobalLimiter:       mcpLimiter,
		IsMaintenance:       embedderWorker.IsBatchActive,
		GetCrawlerStatus:    crawlerWorker.Status,
		GetEmbedderStatus:   embedderWorker.Status,
	})
	if err != nil {
		slog.Error("MCP configuration error", "err", err)
		os.Exit(1)
	}

	publicHandler := web.NewHandler(web.Deps{
		DB:                database,
		GPUPinger:         gpuClient,
		GPUConfigured:     gpuClient.Available(),
		SearchEngine:      searchService,
		MCPHandler:        mcpHandler,
		MCPHealthStatus:   mcpHandler.HealthStatus,
		AuthStore:         database,
		OAuthServer:       oauthServer,
		SessionManager:    sessionMgr,
		PasswordHasher:    passwordHasher,
		PublicBaseURL:     cfg.PublicBaseURL,
		AllowAnonymous:    cfg.MCPAllowAnonymous,
		IsMaintenance:     embedderWorker.IsBatchActive,
		GetCrawlerStatus:  crawlerWorker.Status,
		GetEmbedderStatus: embedderWorker.Status,
		TrustProxyHeaders: true,
	})

	publicAddr := net.JoinHostPort(cfg.PublicHost, strconv.Itoa(cfg.PublicPort))
	publicSrv := &http.Server{
		Addr:              publicAddr,
		Handler:           publicHandler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      90 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}

	var adminSrv *http.Server
	var adminBindAddr string
	if adminCfg.Enabled {
		adminBindAddr, err = admin.ResolveBindAddr(adminCfg, nil)
		if err != nil {
			slog.Error("failed to resolve ADMIN_BIND_CIDR interface IP", "err", err)
			os.Exit(1)
		}
		adminHandler, err := admin.NewHandler(admin.HandlerDeps{
			Config:                   adminCfg,
			SettingsStore:            database,
			UserStore:                database,
			SearchEngine:             searchService,
			GetCrawlerStatus:         crawlerWorker.Status,
			GetEmbedderStatus:        embedderWorker.Status,
			OnStorefrontDelayUpdated: steamClient.SetStorefrontDelayMS,
			DisableUsers:             cfg.MCPAllowAnonymous,
		})
		if err != nil {
			slog.Error("failed to initialize internal Admin API", "err", err)
			os.Exit(1)
		}
		adminSrv = &http.Server{
			Addr:              adminBindAddr,
			Handler:           adminHandler,
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       15 * time.Second,
			WriteTimeout:      30 * time.Second,
			IdleTimeout:       60 * time.Second,
			MaxHeaderBytes:    16 << 10,
		}
	}

	// Bind listeners synchronously before launching background workers.
	publicLn, err := net.Listen("tcp", publicAddr)
	if err != nil {
		slog.Error("failed to bind public listener", "bind", publicAddr, "err", err)
		os.Exit(1)
	}
	publicLn = netutil.LimitListener(publicLn, defaultMaxPublicConns)
	var adminLn net.Listener
	if adminSrv != nil {
		adminLn, err = net.Listen("tcp", adminBindAddr)
		if err != nil {
			_ = publicLn.Close()
			slog.Error("failed to bind admin listener", "bind", adminBindAddr, "err", err)
			os.Exit(1)
		}
		adminLn = netutil.LimitListener(adminLn, defaultMaxAdminConns)
	}

	// Start background workers on a child context so fatal server exits cancel them immediately.
	workerCtx, cancelWorkers := context.WithCancel(rootCtx)
	defer cancelWorkers()
	crawlerWorker.Start(workerCtx)
	embedderWorker.Start(workerCtx)

	var reaperWG sync.WaitGroup
	if !cfg.MCPAllowAnonymous {
		reaperWG.Add(1)
		go func() {
			defer reaperWG.Done()
			ticker := time.NewTicker(15 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-workerCtx.Done():
					return
				case <-ticker.C:
					reapCtx, cancelReap := context.WithTimeout(workerCtx, 10*time.Second)
					if err := database.ReapExpiredAuth(reapCtx); err != nil {
						slog.Warn("auth expiry reaper error", "err", err)
					}
					cancelReap()
				}
			}
		}()
	}

	mcpAuthState := "oauth2.1"
	if cfg.MCPAllowAnonymous {
		mcpAuthState = "public"
	} else if cfg.MCPBearerToken != "" {
		mcpAuthState = "oauth2.1+static-bearer"
	}
	slog.Info("public API + Web UI + MCP starting",
		"bind", publicAddr,
		"max_conns", defaultMaxPublicConns,
		"public_base_url", cfg.PublicBaseURL,
		"mcp_auth", mcpAuthState,
		"gpu_worker_configured", gpuClient.Available(),
	)

	errCh := make(chan error, 2)
	go func() {
		if err := publicSrv.Serve(publicLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("public server: %w", err)
		}
	}()

	if adminSrv != nil {
		slog.Info("internal Admin API starting",
			"bind", adminBindAddr,
			"max_conns", defaultMaxAdminConns,
			"allow_cidr", adminCfg.AllowCIDR.String(),
			"token_required", adminCfg.Token != "",
		)
		go func() {
			if err := adminSrv.Serve(adminLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("admin server: %w", err)
			}
		}()
	} else {
		slog.Info("internal Admin API disabled (ADMIN_BIND_CIDR not set)")
	}

	var fatalErr error
	select {
	case <-rootCtx.Done():
		slog.Info("shutdown signal received; stopping servers and workers")
	case srvErr := <-errCh:
		fatalErr = srvErr
		slog.Error("HTTP server exited unexpectedly", "err", srvErr)
		cancelWorkers()
		stopSignals()
	}

	// Graceful teardown: cancel workers, shut down HTTP servers concurrently, await workers, close DB.
	cancelWorkers()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	var srvWG sync.WaitGroup
	if adminSrv != nil {
		srvWG.Add(1)
		go func() {
			defer srvWG.Done()
			if err := adminSrv.Shutdown(shutdownCtx); err != nil {
				slog.Warn("admin server shutdown error", "err", err)
			}
		}()
	}
	srvWG.Add(1)
	go func() {
		defer srvWG.Done()
		if err := publicSrv.Shutdown(shutdownCtx); err != nil {
			slog.Warn("public server shutdown error", "err", err)
		}
	}()
	srvWG.Wait()

	reaperWG.Wait()
	embedderWorker.Stop()
	crawlerWorker.Stop()
	database.Close()
	if fatalErr != nil {
		slog.Error("steam.cubus.sh exiting with error", "err", fatalErr)
		os.Exit(1)
	}
	slog.Info("steam.cubus.sh shutdown complete")
}
