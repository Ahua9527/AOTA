package middleware

import (
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

// Property: only configured admin tokens authenticate as admin; empty and
// arbitrary tokens never do, and matchAnyToken is exact.
func TestPropertyAdminTokenMatchIsExact(t *testing.T) {
	rng := rand.New(rand.NewSource(70007))
	alphabet := "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_."
	randStr := func(minLen, maxLen int) string {
		n := minLen + rng.Intn(maxLen-minLen+1)
		b := make([]byte, n)
		for i := range b {
			b[i] = alphabet[rng.Intn(len(alphabet))]
		}
		return string(b)
	}

	cfg := config.Default()
	cfg.Auth.AdminTokens = []string{"adm-secret-01", "adm-secret-02", ""}

	if matchAnyToken(cfg.Auth.AdminTokens, "") {
		t.Fatal("empty token matched")
	}
	for _, tok := range []string{"adm-secret-01", "adm-secret-02"} {
		if p, err := Authenticate(cfg, nil, tok); err != nil || p == nil || !p.Admin {
			t.Fatalf("admin token %q not accepted: %+v %v", tok, p, err)
		}
	}
	for i := 0; i < 300; i++ {
		tok := randStr(1, 32)
		if tok == "adm-secret-01" || tok == "adm-secret-02" {
			continue
		}
		if p, err := Authenticate(cfg, nil, tok); err != nil || p != nil {
			t.Fatalf("random token %q unexpectedly authorized: %+v %v", tok, p, err)
		}
	}
}

func TestAuthenticateSingleJoinAndZeroProductToken(t *testing.T) {
	counter := &sqlCounterLogger{recordSQLs: true}
	db := openAuthBenchDB(t, counter)
	cfg := config.Default()
	cfg.Auth.AdminTokens = []string{"adm-secret"}

	secretMulti := PersonalTokenPrefix + "100000000000000000000000000000000000000000000001"
	secretZero := PersonalTokenPrefix + "200000000000000000000000000000000000000000000002"
	seedBenchPersonalToken(t, db, "tok_multi", "Multi", secretMulti, []string{"prd_1", "prd_2"})
	seedBenchPersonalToken(t, db, "tok_zero", "Zero", secretZero, nil)

	// Cold authenticate for multi-product token: exactly 1 SQL query, no token_ciphertext.
	counter.reset()
	p, err := Authenticate(cfg, db, secretMulti)
	if err != nil || p == nil || p.Admin || p.TokenID != "tok_multi" || p.Name != "Multi" {
		t.Fatalf("unexpected multi principal: p=%+v err=%v", p, err)
	}
	if !p.CanAccessProduct("prd_1") || !p.CanAccessProduct("prd_2") || p.CanAccessProduct("prd_3") {
		t.Fatalf("unexpected product grants: %+v", p.Products)
	}
	n, sqls := counter.snapshot()
	if n != 1 {
		t.Fatalf("cold Authenticate ran %d SQL queries, want 1: %v", n, sqls)
	}
	if !strings.Contains(strings.ToUpper(sqls[0]), "LEFT JOIN") || strings.Contains(strings.ToLower(sqls[0]), "token_ciphertext") || strings.Contains(sqls[0], "SELECT *") {
		t.Fatalf("unexpected auth SQL: %s", sqls[0])
	}

	// Warm authenticate hits cache: 0 SQL queries.
	counter.reset()
	p2, err := Authenticate(cfg, db, secretMulti)
	if err != nil || p2 == nil || !p2.CanAccessProduct("prd_1") || !p2.CanAccessProduct("prd_2") {
		t.Fatalf("warm Authenticate failed: p=%+v err=%v", p2, err)
	}
	if n, sqls := counter.snapshot(); n != 0 {
		t.Fatalf("warm Authenticate ran %d SQL queries, want 0: %v", n, sqls)
	}

	// 0-product token: LEFT JOIN returns 1 row with NULL product_id -> valid Principal with non-nil empty Products map.
	counter.reset()
	pz, err := Authenticate(cfg, db, secretZero)
	if err != nil || pz == nil || pz.Admin || pz.TokenID != "tok_zero" || pz.Name != "Zero" {
		t.Fatalf("0-product token failed auth: p=%+v err=%v", pz, err)
	}
	if pz.Products == nil || len(pz.Products) != 0 || pz.CanAccessProduct("prd_1") {
		t.Fatalf("0-product token unexpected grants: %+v", pz.Products)
	}
	if n, _ := counter.snapshot(); n != 1 {
		t.Fatalf("0-product cold Authenticate ran %d SQL, want 1", n)
	}
	// Mutating returned empty map must not panic or affect subsequent cache hits.
	pz.Products["prd_mutated"] = true
	pz2, err := Authenticate(cfg, db, secretZero)
	if err != nil || pz2 == nil || pz2.CanAccessProduct("prd_mutated") || len(pz2.Products) != 0 {
		t.Fatalf("0-product cached map was mutated across requests: %+v err=%v", pz2, err)
	}
}

func TestAuthCacheDefensiveCloneIsolation(t *testing.T) {
	db := openAuthBenchDB(t, nil)
	cfg := config.Default()
	secret := PersonalTokenPrefix + "300000000000000000000000000000000000000000000003"
	seedBenchPersonalToken(t, db, "tok_clone", "Alice", secret, []string{"prd_a"})

	p1, err := Authenticate(cfg, db, secret)
	if err != nil || p1 == nil {
		t.Fatalf("Authenticate p1: %+v %v", p1, err)
	}
	// Simulate handler mutation (e.g. aota_create_product adding a product to principal.Products)
	// and adversarial tampering with fields.
	p1.Admin = true
	p1.Name = "Tampered"
	p1.TokenID = "tok_other"
	p1.Products["prd_leaked"] = true
	delete(p1.Products, "prd_a")

	p2, err := Authenticate(cfg, db, secret)
	if err != nil || p2 == nil {
		t.Fatalf("Authenticate p2: %+v %v", p2, err)
	}
	if p2.Admin || p2.Name != "Alice" || p2.TokenID != "tok_clone" {
		t.Fatalf("cached principal fields mutated: %+v", p2)
	}
	if !p2.CanAccessProduct("prd_a") || p2.CanAccessProduct("prd_leaked") {
		t.Fatalf("cached principal Products map mutated: %+v", p2.Products)
	}
}

func TestAuthCacheImmediateGORMHookInvalidation(t *testing.T) {
	counter := &sqlCounterLogger{}
	db := openAuthBenchDB(t, counter)
	cfg := config.Default()
	secret1 := PersonalTokenPrefix + "400000000000000000000000000000000000000000000004"
	secret2 := PersonalTokenPrefix + "500000000000000000000000000000000000000000000005"
	seedBenchPersonalToken(t, db, "tok_hook", "HookUser", secret1, []string{"prd_1", "prd_2"})

	// Warm cache.
	if p, err := Authenticate(cfg, db, secret1); err != nil || p == nil || !p.CanAccessProduct("prd_2") {
		t.Fatalf("warm auth: %+v %v", p, err)
	}

	// Unrelated table writes (e.g. events) must NOT invalidate the auth cache.
	if err := db.Create(&store.Event{Type: "download", ProductID: "prd_1"}).Error; err != nil {
		t.Fatalf("create event: %v", err)
	}
	counter.reset()
	if p, err := Authenticate(cfg, db, secret1); err != nil || p == nil {
		t.Fatalf("auth after event: %+v %v", p, err)
	}
	if n, _ := counter.snapshot(); n != 0 {
		t.Fatalf("unrelated event write evicted auth cache: ran %d SQL", n)
	}

	// Removing a product grant via GORM must immediately invalidate cache.
	if err := db.Where("token_id = ? AND product_id = ?", "tok_hook", "prd_2").Delete(&store.AccessTokenProduct{}).Error; err != nil {
		t.Fatalf("delete grant: %v", err)
	}
	p, err := Authenticate(cfg, db, secret1)
	if err != nil || p == nil || !p.CanAccessProduct("prd_1") || p.CanAccessProduct("prd_2") {
		t.Fatalf("removed product grant still cached: %+v err=%v", p, err)
	}

	// Adding a product grant via GORM must immediately invalidate cache.
	if err := db.Create(&store.AccessTokenProduct{TokenID: "tok_hook", ProductID: "prd_3"}).Error; err != nil {
		t.Fatalf("add grant: %v", err)
	}
	p, err = Authenticate(cfg, db, secret1)
	if err != nil || p == nil || !p.CanAccessProduct("prd_3") {
		t.Fatalf("new product grant not immediately visible: %+v err=%v", p, err)
	}

	// Rotating token_hash via GORM must immediately reject old secret and accept new secret.
	if err := db.Model(&store.AccessToken{ID: "tok_hook"}).Updates(map[string]any{
		"token_hash":   HashToken(secret2),
		"token_prefix": secret2[:12],
	}).Error; err != nil {
		t.Fatalf("rotate token: %v", err)
	}
	if p, err := Authenticate(cfg, db, secret1); err != nil || p != nil {
		t.Fatalf("rotated-out secret still accepted: %+v err=%v", p, err)
	}
	if p, err := Authenticate(cfg, db, secret2); err != nil || p == nil || !p.CanAccessProduct("prd_3") {
		t.Fatalf("rotated-in secret rejected: %+v err=%v", p, err)
	}

	// Deleting token via GORM must immediately reject secret.
	if err := db.Delete(&store.AccessToken{ID: "tok_hook"}).Error; err != nil {
		t.Fatalf("delete token: %v", err)
	}
	if p, err := Authenticate(cfg, db, secret2); err != nil || p != nil {
		t.Fatalf("deleted token still accepted: %+v err=%v", p, err)
	}

	// Unknown / empty table statements conservatively invalidate.
	if !shouldInvalidateAuthCache(nil) {
		t.Fatal("nil tx should conservatively invalidate")
	}
	if !shouldInvalidateAuthCache(&gorm.DB{}) {
		t.Fatal("nil statement should conservatively invalidate")
	}
	if !shouldInvalidateAuthCache(&gorm.DB{Statement: &gorm.Statement{Table: ""}}) {
		t.Fatal("empty table name should conservatively invalidate")
	}
	if shouldInvalidateAuthCache(&gorm.DB{Statement: &gorm.Statement{Table: "events"}}) {
		t.Fatal("events table should not invalidate auth cache")
	}
}

func TestAuthCacheNoNegativeCachingAndBoundedSize(t *testing.T) {
	counter := &sqlCounterLogger{}
	db := openAuthBenchDB(t, counter)
	cfg := config.Default()

	validSecret := PersonalTokenPrefix + "600000000000000000000000000000000000000000000006"
	seedBenchPersonalToken(t, db, "tok_valid", "Valid", validSecret, []string{"prd_1"})

	if p, err := Authenticate(cfg, db, validSecret); err != nil || p == nil {
		t.Fatalf("seed valid auth: %+v %v", p, err)
	}

	// Spray 1,500 invalid personal tokens: none may be cached or evict valid entries.
	for i := 0; i < 1500; i++ {
		bad := fmt.Sprintf("%sspray_%040d", PersonalTokenPrefix, i)
		if p, err := Authenticate(cfg, db, bad); err != nil || p != nil {
			t.Fatalf("invalid token %d unexpectedly accepted: %+v %v", i, p, err)
		}
	}
	ac, _ := authCacheFor(db)
	ac.mu.RLock()
	sizeAfterSpray := len(ac.entries)
	ac.mu.RUnlock()
	if sizeAfterSpray != 1 {
		t.Fatalf("negative caching or eviction occurred under token spray: entries=%d, want 1", sizeAfterSpray)
	}
	counter.reset()
	if p, err := Authenticate(cfg, db, validSecret); err != nil || p == nil {
		t.Fatalf("valid token failed after spray: %+v %v", p, err)
	}
	if n, _ := counter.snapshot(); n != 0 {
		t.Fatalf("valid token was evicted by token spray: ran %d SQL", n)
	}

	// Inserting more than defaultAuthCacheMaxEntries valid tokens must stay strictly bounded.
	tokens := make([]store.AccessToken, 0, defaultAuthCacheMaxEntries+32)
	secrets := make([]string, 0, defaultAuthCacheMaxEntries+32)
	for i := 0; i < defaultAuthCacheMaxEntries+32; i++ {
		sec := fmt.Sprintf("%sbound_%040d", PersonalTokenPrefix, i)
		secrets = append(secrets, sec)
		tokens = append(tokens, store.AccessToken{
			ID:          fmt.Sprintf("tok_b_%04d", i),
			Name:        "Bounded",
			TokenHash:   HashToken(sec),
			TokenPrefix: sec[:12],
		})
	}
	if err := db.CreateInBatches(tokens, 200).Error; err != nil {
		t.Fatalf("batch seed tokens: %v", err)
	}
	for _, sec := range secrets {
		if p, err := Authenticate(cfg, db, sec); err != nil || p == nil {
			t.Fatalf("auth bounded token failed: %+v %v", p, err)
		}
		ac.mu.RLock()
		n := len(ac.entries)
		ac.mu.RUnlock()
		if n > defaultAuthCacheMaxEntries {
			t.Fatalf("auth cache exceeded max bound: %d > %d", n, defaultAuthCacheMaxEntries)
		}
	}
}

func TestAuthCacheTTLExpirationAndServerlessDisabled(t *testing.T) {
	counter := &sqlCounterLogger{}
	db := openAuthBenchDB(t, counter)
	secret := PersonalTokenPrefix + "700000000000000000000000000000000000000000000007"
	seedBenchPersonalToken(t, db, "tok_ttl", "Initial", secret, []string{"prd_1"})

	// Serverless config (ReadCacheTTL() == 0) disables auth cache completely.
	serverlessCfg := config.Default()
	serverlessCfg.Server.Serverless = true
	if p, err := Authenticate(serverlessCfg, db, secret); err != nil || p == nil || p.Name != "Initial" {
		t.Fatalf("serverless initial auth: %+v %v", p, err)
	}
	// Bypass GORM callbacks via raw SQL to prove cache is genuinely disabled.
	if err := db.Exec("UPDATE access_tokens SET name = 'ServerlessFresh' WHERE id = 'tok_ttl'").Error; err != nil {
		t.Fatal(err)
	}
	if p, err := Authenticate(serverlessCfg, db, secret); err != nil || p == nil || p.Name != "ServerlessFresh" {
		t.Fatalf("serverless mode served stale cached token: %+v %v", p, err)
	}

	// Explicit read_cache_ttl_seconds = 0 also disables auth cache.
	zero := 0
	zeroCfg := config.Default()
	zeroCfg.Server.ReadCacheTTLSeconds = &zero
	if err := db.Exec("UPDATE access_tokens SET name = 'ZeroTTLFresh' WHERE id = 'tok_ttl'").Error; err != nil {
		t.Fatal(err)
	}
	if p, err := Authenticate(zeroCfg, db, secret); err != nil || p == nil || p.Name != "ZeroTTLFresh" {
		t.Fatalf("read_cache_ttl_seconds=0 served stale cached token: %+v %v", p, err)
	}

	// ConfigureAuthCache(db, shortTTL) caches within TTL and expires cleanly afterward.
	cfg := config.Default()
	ConfigureAuthCache(db, 35*time.Millisecond)
	if p, err := Authenticate(cfg, db, secret); err != nil || p == nil || p.Name != "ZeroTTLFresh" {
		t.Fatalf("short TTL warm auth: %+v %v", p, err)
	}
	counter.reset()
	if p, err := Authenticate(cfg, db, secret); err != nil || p == nil {
		t.Fatalf("short TTL hit: %+v %v", p, err)
	}
	if n, _ := counter.snapshot(); n != 0 {
		t.Fatalf("expected cache hit within TTL, ran %d SQL", n)
	}
	if err := db.Exec("UPDATE access_tokens SET name = 'AfterExpiry' WHERE id = 'tok_ttl'").Error; err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if p, err := Authenticate(cfg, db, secret); err != nil || p == nil || p.Name != "AfterExpiry" {
		t.Fatalf("cache did not expire after TTL: %+v %v", p, err)
	}

	// ConfigureAuthCache(db, 0) clears existing entries and disables caching immediately.
	ConfigureAuthCache(db, 0)
	if err := db.Exec("UPDATE access_tokens SET name = 'DisabledNow' WHERE id = 'tok_ttl'").Error; err != nil {
		t.Fatal(err)
	}
	if p, err := Authenticate(cfg, db, secret); err != nil || p == nil || p.Name != "DisabledNow" {
		t.Fatalf("ConfigureAuthCache(db, 0) served stale entry: %+v %v", p, err)
	}
}

func TestAuthCacheConcurrentMultiTenantRace(t *testing.T) {
	db := openAuthBenchDB(t, nil)
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1) // match AOTA SQLite config for concurrent SQLite writes under -race
	cfg := config.Default()
	secretA := PersonalTokenPrefix + "800000000000000000000000000000000000000000000008"
	secretB := PersonalTokenPrefix + "900000000000000000000000000000000000000000000009"
	seedBenchPersonalToken(t, db, "tok_race_a", "TenantA", secretA, []string{"prd_a"})
	seedBenchPersonalToken(t, db, "tok_race_b", "TenantB", secretB, []string{"prd_b"})

	// Eagerly register hooks via RequirePrincipal (matching router setup).
	_ = RequirePrincipal(cfg, db)

	const workers = 32
	const iters = 80
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for g := 0; g < workers; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				switch id % 4 {
				case 0:
					p, err := Authenticate(cfg, db, secretA)
					if err != nil || p == nil {
						errCh <- fmt.Errorf("worker %d tokenA auth failed: p=%+v err=%v", id, p, err)
						return
					}
					if p.Admin || p.TokenID != "tok_race_a" || !p.CanAccessProduct("prd_a") || p.CanAccessProduct("prd_b") || p.CanAccessProduct("prd_injected") {
						errCh <- fmt.Errorf("worker %d tokenA cross-tenant contamination: %+v", id, p)
						return
					}
					// Mutate returned map heavily to test defensive clone under -race.
					p.Products["prd_injected"] = true
					p.Products["prd_b"] = true
					delete(p.Products, "prd_a")
				case 1:
					p, err := Authenticate(cfg, db, secretB)
					if err != nil || p == nil {
						errCh <- fmt.Errorf("worker %d tokenB auth failed: p=%+v err=%v", id, p, err)
						return
					}
					if p.Admin || p.TokenID != "tok_race_b" || !p.CanAccessProduct("prd_b") || p.CanAccessProduct("prd_a") || p.CanAccessProduct("prd_injected") {
						errCh <- fmt.Errorf("worker %d tokenB cross-tenant contamination: %+v", id, p)
						return
					}
					p.Products["prd_injected"] = true
					delete(p.Products, "prd_b")
				case 2:
					// Exercise negative lookups concurrently.
					if p, err := Authenticate(cfg, db, PersonalTokenPrefix+"ffffffffffffffffffffffffffffffffffffffffffffffff"); err != nil || p != nil {
						errCh <- fmt.Errorf("worker %d invalid token accepted: %+v %v", id, p, err)
						return
					}
				case 3:
					// Interleave real GORM mutations on access_token_products + cache invalidations.
					if i%10 == 0 {
						extra := fmt.Sprintf("prd_dyn_%d_%d", id, i)
						if err := db.Create(&store.AccessTokenProduct{TokenID: "tok_race_a", ProductID: extra}).Error; err != nil {
							errCh <- fmt.Errorf("worker %d grant add: %v", id, err)
							return
						}
						if err := db.Where("token_id = ? AND product_id = ?", "tok_race_a", extra).Delete(&store.AccessTokenProduct{}).Error; err != nil {
							errCh <- fmt.Errorf("worker %d grant del: %v", id, err)
							return
						}
					} else {
						InvalidateAuthCache(db)
					}
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}
