package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

type sqlCounterLogger struct {
	count      atomic.Int64
	recordSQLs bool
	mu         sync.Mutex
	sqls       []string
}

func (l *sqlCounterLogger) LogMode(logger.LogLevel) logger.Interface { return l }
func (l *sqlCounterLogger) Info(context.Context, string, ...any)     {}
func (l *sqlCounterLogger) Warn(context.Context, string, ...any)     {}
func (l *sqlCounterLogger) Error(context.Context, string, ...any)    {}
func (l *sqlCounterLogger) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	l.count.Add(1)
	if l.recordSQLs && fc != nil {
		sqlStr, _ := fc()
		l.mu.Lock()
		l.sqls = append(l.sqls, sqlStr)
		l.mu.Unlock()
	}
}

func (l *sqlCounterLogger) reset() {
	l.count.Store(0)
	l.mu.Lock()
	l.sqls = l.sqls[:0]
	l.mu.Unlock()
}

func (l *sqlCounterLogger) snapshot() (int64, []string) {
	l.mu.Lock()
	cp := make([]string, len(l.sqls))
	copy(cp, l.sqls)
	l.mu.Unlock()
	return l.count.Load(), cp
}

func openAuthBenchDB(tb testing.TB, l logger.Interface) *gorm.DB {
	tb.Helper()
	if l == nil {
		l = logger.Default.LogMode(logger.Silent)
	}
	db, err := gorm.Open(sqlite.Open(filepath.Join(tb.TempDir(), "auth_bench.db")), &gorm.Config{
		Logger: l,
	})
	if err != nil {
		tb.Fatalf("open db: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		tb.Fatalf("db.DB(): %v", err)
	}
	tb.Cleanup(func() { _ = sqlDB.Close() })
	if err := store.AutoMigrate(db); err != nil {
		tb.Fatalf("automigrate: %v", err)
	}
	return db
}

func seedBenchPersonalToken(tb testing.TB, db *gorm.DB, id, name, secret string, productIDs []string) {
	tb.Helper()
	tok := store.AccessToken{
		ID:              id,
		Name:            name,
		TokenHash:       HashToken(secret),
		TokenPrefix:     secret[:12],
		TokenCiphertext: make([]byte, 96), // realistic AES-GCM sealed payload size
	}
	if err := db.Create(&tok).Error; err != nil {
		tb.Fatalf("create token: %v", err)
	}
	for _, pid := range productIDs {
		if err := db.Create(&store.AccessTokenProduct{TokenID: id, ProductID: pid}).Error; err != nil {
			tb.Fatalf("create token product: %v", err)
		}
	}
}

func BenchmarkRequirePrincipalAdmin(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	counter := &sqlCounterLogger{}
	db := openAuthBenchDB(b, counter)
	cfg := config.Default()
	cfg.Auth.AdminTokens = []string{"bench-admin-token-01"}

	r := gin.New()
	r.GET("/ping", RequirePrincipal(cfg, db), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	counter.count.Store(0)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodGet, "/ping", nil)
		req.Header.Set("X-Auth-Token", "bench-admin-token-01")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("status=%d", w.Code)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(counter.count.Load())/float64(b.N), "sql/op")
}

func BenchmarkRequirePrincipalPersonalToken(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	counter := &sqlCounterLogger{}
	db := openAuthBenchDB(b, counter)
	cfg := config.Default()
	cfg.Auth.AdminTokens = []string{"bench-admin-token-01"}
	secret := PersonalTokenPrefix + "0123456789abcdef0123456789abcdef0123456789abcdef"
	seedBenchPersonalToken(b, db, "tok_bench1", "Bench Member", secret, []string{"prd_a", "prd_b", "prd_c"})

	r := gin.New()
	r.GET("/ping", RequirePrincipal(cfg, db), func(c *gin.Context) {
		if !PrincipalFrom(c).CanAccessProduct("prd_b") {
			c.Status(http.StatusForbidden)
			return
		}
		c.Status(http.StatusOK)
	})

	// Warm one request outside timed loop.
	warmReq := httptest.NewRequest(http.MethodGet, "/ping", nil)
	warmReq.Header.Set("X-Auth-Token", secret)
	warmW := httptest.NewRecorder()
	r.ServeHTTP(warmW, warmReq)
	if warmW.Code != http.StatusOK {
		b.Fatalf("warm status=%d", warmW.Code)
	}

	counter.count.Store(0)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodGet, "/ping", nil)
		req.Header.Set("X-Auth-Token", secret)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("status=%d", w.Code)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(counter.count.Load())/float64(b.N), "sql/op")
}

func BenchmarkRequirePrincipalPersonalTokenNoCache(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	counter := &sqlCounterLogger{}
	db := openAuthBenchDB(b, counter)
	cfg := config.Default()
	cfg.Auth.AdminTokens = []string{"bench-admin-token-01"}
	cfg.Server.Serverless = true // ReadCacheTTL() == 0
	secret := PersonalTokenPrefix + "fedcba9876543210fedcba9876543210fedcba9876543210"
	seedBenchPersonalToken(b, db, "tok_bench2", "Cold Member", secret, []string{"prd_a", "prd_b", "prd_c"})

	r := gin.New()
	r.GET("/ping", RequirePrincipal(cfg, db), func(c *gin.Context) {
		if !PrincipalFrom(c).CanAccessProduct("prd_b") {
			c.Status(http.StatusForbidden)
			return
		}
		c.Status(http.StatusOK)
	})

	counter.count.Store(0)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodGet, "/ping", nil)
		req.Header.Set("X-Auth-Token", secret)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("status=%d", w.Code)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(counter.count.Load())/float64(b.N), "sql/op")
}

func BenchmarkRequirePrincipalPersonalTokenParallel(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	counter := &sqlCounterLogger{}
	db := openAuthBenchDB(b, counter)
	cfg := config.Default()
	cfg.Auth.AdminTokens = []string{"bench-admin-token-01"}
	secret := PersonalTokenPrefix + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	seedBenchPersonalToken(b, db, "tok_bench3", "Parallel Member", secret, []string{"prd_a", "prd_b"})

	r := gin.New()
	r.GET("/ping", RequirePrincipal(cfg, db), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	warmReq := httptest.NewRequest(http.MethodGet, "/ping", nil)
	warmReq.Header.Set("X-Auth-Token", secret)
	r.ServeHTTP(httptest.NewRecorder(), warmReq)

	counter.count.Store(0)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			req := httptest.NewRequest(http.MethodGet, "/ping", nil)
			req.Header.Set("X-Auth-Token", secret)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				b.Errorf("status=%d", w.Code)
			}
		}
	})
	b.StopTimer()
	b.ReportMetric(float64(counter.count.Load())/float64(b.N), "sql/op")
}
