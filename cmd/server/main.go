package main

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"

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
	if err := os.MkdirAll(cfg.Server.DataDir, 0o755); err != nil {
		log.Fatalf("mkdir data dir: %v", err)
	}
	if cfg.Server.DBPath == "" {
		if cfg.Server.DBPath, err = defaultDBPath(cfg.Server.DataDir); err != nil {
			log.Fatal(err)
		}
	}
	db, err := store.OpenDB(cfg.Server.DBPath)
	if err != nil {
		log.Fatalf("open db failed: %v", err)
	}
	if err := store.AutoMigrate(db); err != nil {
		log.Fatalf("migrate failed: %v", err)
	}

	g := gin.New()
	g.Use(gin.LoggerWithConfig(gin.LoggerConfig{SkipQueryString: true}), gin.Recovery())
	if cfg.Server.LANCache.Origin != "" {
		if err := g.SetTrustedProxies(cfg.Server.LANCache.TrustedProxies); err != nil {
			log.Fatalf("configure LAN cache trusted proxies: %v", err)
		}
	}
	g.StaticFS("/static/front", http.FS(web.Front()))
	g.StaticFS("/static/admin", http.FS(web.Admin()))
	server.RegisterRoutes(g, db, cfg)
	go handlers.RunWebhookNotifier(db, cfg)
	go handlers.RunBackupScheduler(db)
	go handlers.RunDirectUploads(db, cfg)

	if cfg.Server.Port == "" {
		cfg.Server.Port = "8000"
	}
	log.Printf("aota-server %s (%s) listening on :%s", version, commit, cfg.Server.Port)
	log.Fatal(g.Run(":" + cfg.Server.Port))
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
