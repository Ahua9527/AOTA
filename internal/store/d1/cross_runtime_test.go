package d1_test

import (
	"bufio"
	"bytes"
	"database/sql"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/store"
	"github.com/Ahua9527/AOTA/internal/store/d1"
)

// TestCrossRuntimeGoDriverToCloudflareWorkerBridge boots the real TypeScript
// deploy/cloudflare/src/d1_bridge.ts inside Node 26 backed by node:sqlite and
// migrations/0001_init.sql, proving end-to-end wire compatibility between Go
// GORM and the Cloudflare Worker D1 bridge.
func TestCrossRuntimeGoDriverToCloudflareWorkerBridge(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	bridgeScript := `
import http from 'node:http'
import { handleD1Bridge } from './deploy/cloudflare/src/d1_bridge.ts'
import { createMockEnv } from './deploy/cloudflare/src/test/mock_env.ts'

const { env } = createMockEnv({ D1_PROXY_SECRET: 'cross-runtime-secret-12345' })
const server = http.createServer(async (req, res) => {
  const chunks = []
  for await (const c of req) chunks.push(c)
  const body = Buffer.concat(chunks)
  const url = new URL(req.url || '/', 'http://127.0.0.1')
  const webReq = new Request(url.toString(), {
    method: req.method,
    headers: req.headers,
    body: req.method === 'POST' ? body : undefined,
  })
  const webRes = await handleD1Bridge(webReq, env, url.pathname)
  res.writeHead(webRes.status, Object.fromEntries(webRes.headers.entries()))
  res.end(Buffer.from(await webRes.arrayBuffer()))
})
server.listen(0, '127.0.0.1', () => {
  const addr = server.address()
  console.log('READY:' + addr.port)
})
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", bridgeScript)
	cmd.Dir = root
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start node bridge: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() {
		t.Fatalf("node bridge exited before ready: %s", stderr.String())
	}
	line := scanner.Text()
	port, ok := strings.CutPrefix(line, "READY:")
	if !ok {
		t.Fatalf("unexpected node output: %q stderr=%s", line, stderr.String())
	}

	conn, err := d1.NewConnector(d1.Config{
		ProxyURL:    "http://127.0.0.1:" + port + "/_internal/d1",
		ProxySecret: []byte("cross-runtime-secret-12345"),
	})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB := sql.OpenDB(conn)
	defer sqlDB.Close()

	db, err := gorm.Open(sqlite.New(sqlite.Config{Conn: sqlDB}), &gorm.Config{
		PrepareStmt:              false,
		SkipDefaultTransaction:   true,
		DisableNestedTransaction: true,
	})
	if err != nil {
		t.Fatalf("gorm open against TS bridge: %v", err)
	}

	// Idempotent AutoMigrate against 0001_init.sql schema
	if err := store.AutoMigrate(db); err != nil {
		t.Fatalf("AutoMigrate over TS bridge failed: %v", err)
	}

	// Write Product + Variant + Release + BLOB SigningSecret + ResignJob
	now := time.Now().UTC().Truncate(time.Millisecond)
	p := store.Product{ID: "prd_xrt", Slug: "xrt", Name: "Cross Runtime", Published: true, CreatedAt: now, UpdatedAt: now}
	if err := db.Create(&p).Error; err != nil {
		t.Fatalf("create product: %v", err)
	}
	blob := []byte{0x00, 0x0a, 0xfe, 0xff, 0x12, 0x34}
	if err := db.Create(&store.SigningSecret{Scope: "team", Name: "xrt.p12", Ciphertext: blob, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("create secret: %v", err)
	}
	var gotSecret store.SigningSecret
	if err := db.Where("scope = ? AND name = ?", "team", "xrt.p12").First(&gotSecret).Error; err != nil || !bytes.Equal(gotSecret.Ciphertext, blob) {
		t.Fatalf("secret round-trip failed: %x err=%v", gotSecret.Ciphertext, err)
	}
	if err := db.Create(&store.ResignJob{ID: "rsj_xrt", ReleaseID: "rel_x", VariantID: "var_x", Status: "pending", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("create resign job: %v", err)
	}
}
