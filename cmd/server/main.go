package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/server"
	"github.com/Ahua9527/AOTA/internal/server/handlers"
	"github.com/Ahua9527/AOTA/internal/store"
	"github.com/Ahua9527/AOTA/internal/web"
)

var (
	version = "dev"
	commit  = "none"
)

func main() {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "serve" {
		args = args[1:]
	}
	if len(args) == 1 && (args[0] == "version" || args[0] == "-v" || args[0] == "--version") {
		fmt.Printf("aota-server %s (%s)\n", version, commit)
		return
	}
	if len(args) > 0 && args[0] == "cache" {
		log.Fatal(runCache(args[1:]))
	}

	fs := flag.NewFlagSet("aota-server", flag.ExitOnError)
	var cfgPath string
	fs.Func("config", "server configuration file (default: config.json if present)", func(p string) error {
		if p == "" {
			return fmt.Errorf("configuration path cannot be empty")
		}
		cfgPath = p
		return nil
	})
	port := fs.String("port", "", "override listen port")
	dataDir := fs.String("data-dir", "", "override data directory")
	dbPath := fs.String("db-path", "", "override SQLite database path")
	_ = fs.Parse(args)
	if fs.NArg() != 0 {
		fs.Usage()
		os.Exit(2)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		log.Fatal(err)
	}
	if *port != "" {
		cfg.Server.Port = *port
	}
	if *dataDir != "" {
		cfg.Server.DataDir, cfg.Server.DBPath = *dataDir, ""
	}
	if *dbPath != "" {
		cfg.Server.DBPath = *dbPath
	}
	if cfg.Server.Database.Driver == "sqlite" {
		if err := os.MkdirAll(cfg.Server.DataDir, 0o755); err != nil {
			log.Fatalf("mkdir data dir: %v", err)
		}
		if cfg.Server.DBPath == "" {
			if cfg.Server.DBPath, err = defaultDBPath(cfg.Server.DataDir); err != nil {
				log.Fatal(err)
			}
		}
	}
	db, err := store.OpenDBWithConfig(cfg)
	if err != nil {
		log.Fatalf("open db failed: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		defer sqlDB.Close()
	}
	if cfg.ShouldAutoMigrate() {
		if err := store.AutoMigrate(db); err != nil {
			log.Fatalf("migrate failed: %v", err)
		}
	}
	if err := store.ApplyStorageBootstrap(db, cfg); err != nil {
		log.Fatalf("apply storage bootstrap failed: %v", err)
	}
	handlers.ConfigureDBReadCache(db, cfg.ReadCacheTTL())

	configureGinMode()
	g := gin.New()
	g.Use(gin.LoggerWithConfig(gin.LoggerConfig{SkipQueryString: true}), gin.Recovery())
	if cfg.Server.LANCache.Origin != "" || cfg.Server.Serverless || len(cfg.Server.LANCache.TrustedProxies) > 0 {
		if err := g.SetTrustedProxies(cfg.Server.LANCache.TrustedProxies); err != nil {
			log.Fatalf("configure trusted proxies: %v", err)
		}
	}
	mountStaticAssets(g)
	server.RegisterRoutes(g, db, cfg)
	var flushTelemetry func(context.Context) error
	if !cfg.Server.Serverless {
		flushTelemetry = handlers.ConfigureAsyncTelemetry(db, cfg)
		go handlers.RunWebhookNotifier(db, cfg)
		go handlers.RunBackupScheduler(db)
		go handlers.RunDirectUploads(db, cfg)
	}

	if cfg.Server.Port == "" {
		cfg.Server.Port = "8000"
	}
	srv := &http.Server{
		Addr:    ":" + cfg.Server.Port,
		Handler: g,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("graceful shutdown error: %v", err)
		}
		if flushTelemetry != nil {
			flushCtx, flushCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer flushCancel()
			if err := flushTelemetry(flushCtx); err != nil {
				log.Printf("telemetry shutdown flush error: %v", err)
			}
		}
	}()
	log.Printf("aota-server %s (%s) listening on :%s (db=%s serverless=%v)", version, commit, cfg.Server.Port, cfg.Server.Database.Driver, cfg.Server.Serverless)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	<-shutdownDone
}

func configureGinMode() {
	if os.Getenv("GIN_MODE") == "" {
		gin.SetMode(gin.ReleaseMode)
	}
}

func mountStaticAssets(g *gin.Engine) {
	frontStatic := server.StaticAssets(web.Front())
	g.GET("/static/front/*filepath", frontStatic)
	g.HEAD("/static/front/*filepath", frontStatic)
	adminStatic := server.StaticAssets(web.Admin())
	g.GET("/static/admin/*filepath", adminStatic)
	g.HEAD("/static/admin/*filepath", adminStatic)
}

// defaultDBPath returns <dataDir>/aota.db. It refuses to start when the data
// directory still holds only the pre-rename fenfa.db: creating an empty aota.db
// there would leave a healthy-looking server with all existing data hidden.
func defaultDBPath(dataDir string) (string, error) {
	path := filepath.Join(dataDir, "aota.db")
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		return path, nil
	}
	legacy := filepath.Join(dataDir, "fenfa.db")
	if _, err := os.Stat(legacy); err != nil {
		return path, nil
	}
	return "", fmt.Errorf("found legacy database %s but no %s; refusing to start with an empty database.\n"+
		"To upgrade from Fenfa, stop the server and rename fenfa.db to aota.db "+
		"(and fenfa.db-wal, fenfa.db-shm, if present, to aota.db-wal, aota.db-shm), "+
		"or set AOTA_DB_PATH (or -db-path) to the old database file", legacy, path)
}
