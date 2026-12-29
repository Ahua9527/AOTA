package cli

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/gin-gonic/gin"

	"github.com/Ahua9527/AOTA/internal/client"
	"github.com/Ahua9527/AOTA/internal/server/handlers"
)

func makeTestPNG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, color.RGBA{R: 30, G: 144, B: 255, A: 255})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

// buildTestAndroidManifestAXML creates a valid Android binary XML manifest
// accepted by github.com/avast/apkparser.
func buildTestAndroidManifestAXML(pkg, versionName string, versionCode int32, label string, minSDK, targetSDK int32) []byte {
	const (
		resXMLType            = 0x0003
		resStringPoolType     = 0x0001
		resXMLResourceMapType = 0x0180
		resXMLStartNamespace  = 0x0100
		resXMLEndNamespace    = 0x0101
		resXMLStartElement    = 0x0102
		resXMLEndElement      = 0x0103
		typeString            = 0x03
		typeIntDec            = 0x10
	)
	stringsList := []string{
		"versionCode",
		"versionName",
		"minSdkVersion",
		"targetSdkVersion",
		"label",
		"icon",
		"android",
		"http://schemas.android.com/apk/res/android",
		"manifest",
		"package",
		pkg,
		versionName,
		"uses-sdk",
		"application",
		label,
		"res/mipmap-xxxhdpi-v4/ic_launcher.png",
	}
	resIDs := []uint32{0x0101021b, 0x0101021c, 0x0101020c, 0x01010270, 0x01010001, 0x01010002}

	var strData bytes.Buffer
	offsets := make([]uint32, len(stringsList))
	for i, s := range stringsList {
		offsets[i] = uint32(strData.Len())
		u16 := utf16.Encode([]rune(s))
		_ = binary.Write(&strData, binary.LittleEndian, uint16(len(u16)))
		for _, c := range u16 {
			_ = binary.Write(&strData, binary.LittleEndian, c)
		}
		_ = binary.Write(&strData, binary.LittleEndian, uint16(0))
	}
	for strData.Len()%4 != 0 {
		strData.WriteByte(0)
	}
	strStart := uint32(28 + len(stringsList)*4)
	var sp bytes.Buffer
	_ = binary.Write(&sp, binary.LittleEndian, uint16(resStringPoolType))
	_ = binary.Write(&sp, binary.LittleEndian, uint16(28))
	_ = binary.Write(&sp, binary.LittleEndian, strStart+uint32(strData.Len()))
	_ = binary.Write(&sp, binary.LittleEndian, uint32(len(stringsList)))
	_ = binary.Write(&sp, binary.LittleEndian, uint32(0))
	_ = binary.Write(&sp, binary.LittleEndian, uint32(0))
	_ = binary.Write(&sp, binary.LittleEndian, strStart)
	_ = binary.Write(&sp, binary.LittleEndian, uint32(0))
	for _, off := range offsets {
		_ = binary.Write(&sp, binary.LittleEndian, off)
	}
	sp.Write(strData.Bytes())

	var rmap bytes.Buffer
	_ = binary.Write(&rmap, binary.LittleEndian, uint16(resXMLResourceMapType))
	_ = binary.Write(&rmap, binary.LittleEndian, uint16(8))
	_ = binary.Write(&rmap, binary.LittleEndian, uint32(8+len(resIDs)*4))
	for _, id := range resIDs {
		_ = binary.Write(&rmap, binary.LittleEndian, id)
	}

	const noIdx = uint32(0xffffffff)
	writeNS := func(buf *bytes.Buffer, typ uint16) {
		_ = binary.Write(buf, binary.LittleEndian, typ)
		_ = binary.Write(buf, binary.LittleEndian, uint16(16))
		_ = binary.Write(buf, binary.LittleEndian, uint32(24))
		_ = binary.Write(buf, binary.LittleEndian, uint32(1))
		_ = binary.Write(buf, binary.LittleEndian, noIdx)
		_ = binary.Write(buf, binary.LittleEndian, uint32(6))
		_ = binary.Write(buf, binary.LittleEndian, uint32(7))
	}
	type attr struct {
		ns, name, rawStr uint32
		valType          uint8
		valData          uint32
	}
	writeStartTag := func(buf *bytes.Buffer, nameIdx uint32, attrs []attr) {
		_ = binary.Write(buf, binary.LittleEndian, uint16(resXMLStartElement))
		_ = binary.Write(buf, binary.LittleEndian, uint16(16))
		_ = binary.Write(buf, binary.LittleEndian, uint32(36+len(attrs)*20))
		_ = binary.Write(buf, binary.LittleEndian, uint32(1))
		_ = binary.Write(buf, binary.LittleEndian, noIdx)
		_ = binary.Write(buf, binary.LittleEndian, noIdx)
		_ = binary.Write(buf, binary.LittleEndian, nameIdx)
		_ = binary.Write(buf, binary.LittleEndian, uint16(20))
		_ = binary.Write(buf, binary.LittleEndian, uint16(20))
		_ = binary.Write(buf, binary.LittleEndian, uint16(len(attrs)))
		_ = binary.Write(buf, binary.LittleEndian, uint16(0))
		_ = binary.Write(buf, binary.LittleEndian, uint16(0))
		_ = binary.Write(buf, binary.LittleEndian, uint16(0))
		for _, a := range attrs {
			_ = binary.Write(buf, binary.LittleEndian, a.ns)
			_ = binary.Write(buf, binary.LittleEndian, a.name)
			_ = binary.Write(buf, binary.LittleEndian, a.rawStr)
			_ = binary.Write(buf, binary.LittleEndian, uint16(8))
			_ = binary.Write(buf, binary.LittleEndian, uint8(0))
			_ = binary.Write(buf, binary.LittleEndian, a.valType)
			_ = binary.Write(buf, binary.LittleEndian, a.valData)
		}
	}
	writeEndTag := func(buf *bytes.Buffer, nameIdx uint32) {
		_ = binary.Write(buf, binary.LittleEndian, uint16(resXMLEndElement))
		_ = binary.Write(buf, binary.LittleEndian, uint16(16))
		_ = binary.Write(buf, binary.LittleEndian, uint32(24))
		_ = binary.Write(buf, binary.LittleEndian, uint32(1))
		_ = binary.Write(buf, binary.LittleEndian, noIdx)
		_ = binary.Write(buf, binary.LittleEndian, noIdx)
		_ = binary.Write(buf, binary.LittleEndian, nameIdx)
	}

	var body bytes.Buffer
	body.Write(sp.Bytes())
	body.Write(rmap.Bytes())
	writeNS(&body, resXMLStartNamespace)
	writeStartTag(&body, 8, []attr{
		{noIdx, 9, 10, typeString, 10},
		{7, 0, noIdx, typeIntDec, uint32(versionCode)},
		{7, 1, 11, typeString, 11},
	})
	writeStartTag(&body, 12, []attr{
		{7, 2, noIdx, typeIntDec, uint32(minSDK)},
		{7, 3, noIdx, typeIntDec, uint32(targetSDK)},
	})
	writeEndTag(&body, 12)
	writeStartTag(&body, 13, []attr{
		{7, 4, 14, typeString, 14},
		{7, 5, 15, typeString, 15},
	})
	writeEndTag(&body, 13)
	writeEndTag(&body, 8)
	writeNS(&body, resXMLEndNamespace)

	var out bytes.Buffer
	_ = binary.Write(&out, binary.LittleEndian, uint16(resXMLType))
	_ = binary.Write(&out, binary.LittleEndian, uint16(8))
	_ = binary.Write(&out, binary.LittleEndian, uint32(8+body.Len()))
	out.Write(body.Bytes())
	return out.Bytes()
}

func makeTestIPA(t *testing.T, dir, name string, payloadMB int) string {
	t.Helper()
	p := filepath.Join(dir, name)
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("Payload/Orbit.app/Info.plist")
	_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>CFBundleIdentifier</key><string>com.example.orbit</string>
  <key>CFBundleShortVersionString</key><string>2.4.0</string>
  <key>CFBundleVersion</key><string>240</string>
  <key>CFBundleDisplayName</key><string>Orbit</string>
  <key>MinimumOSVersion</key><string>16.0</string>
</dict></plist>`))
	iconW, _ := zw.Create("Payload/Orbit.app/AppIcon60x60@2x.png")
	_, _ = iconW.Write(makeTestPNG(120, 120))
	provW, _ := zw.Create("Payload/Orbit.app/embedded.mobileprovision")
	_, _ = provW.Write([]byte("CMS-HEADER<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<plist version=\"1.0\"><dict>" +
		"<key>UUID</key><string>11111111-2222-3333-4444-555555555555</string>" +
		"<key>Name</key><string>Orbit AdHoc</string>" +
		"<key>TeamName</key><string>Orbit Inc</string>" +
		"<key>TeamIdentifier</key><array><string>TEAM123456</string></array>" +
		"<key>ProvisionedDevices</key><array><string>UDID-1</string><string>UDID-2</string></array>" +
		"<key>Entitlements</key><dict><key>application-identifier</key><string>TEAM123456.com.example.orbit</string></dict>" +
		"</dict></plist>CMS-FOOTER"))
	if payloadMB > 0 {
		blob := make([]byte, 4<<20)
		for rem := payloadMB; rem > 0; rem -= 4 {
			n := min(4, rem)
			bw, _ := zw.CreateHeader(&zip.FileHeader{Name: fmt.Sprintf("Payload/Orbit.app/Frameworks/Mod%02d.bin", rem), Method: zip.Store})
			_, _ = bw.Write(blob[:n<<20])
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	return p
}

func makeTestAPK(t *testing.T, dir, name string, payloadMB int) string {
	t.Helper()
	p := filepath.Join(dir, name)
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("AndroidManifest.xml")
	_, _ = w.Write(buildTestAndroidManifestAXML("com.example.orbit", "2.4.0", 240, "Orbit", 24, 34))
	iconW, _ := zw.Create("res/mipmap-xxxhdpi-v4/ic_launcher.png")
	_, _ = iconW.Write(makeTestPNG(192, 192))
	if payloadMB > 0 {
		blob := make([]byte, 4<<20)
		for rem := payloadMB; rem > 0; rem -= 4 {
			n := min(4, rem)
			bw, _ := zw.CreateHeader(&zip.FileHeader{Name: fmt.Sprintf("lib/arm64-v8a/libmod%02d.so", rem), Method: zip.Store})
			_, _ = bw.Write(blob[:n<<20])
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	return p
}

func TestReleaseParseLocalDefaultAndServerParity(t *testing.T) {
	dir := t.TempDir()
	ipaPath := makeTestIPA(t, dir, "Orbit-2.4.0.ipa", 0)
	apkPath := makeTestAPK(t, dir, "Orbit-2.4.0.apk", 0)

	// Clear server/token config: default local parse must work completely offline.
	t.Setenv("AOTA_SERVER", "")
	t.Setenv("AOTA_URL", "")
	t.Setenv("AOTA_TOKEN", "")
	t.Setenv("AOTA_CONFIG", filepath.Join(dir, "missing-config.json"))

	localParsed := map[string]map[string]any{}
	for name, p := range map[string]string{"ipa": ipaPath, "apk": apkPath} {
		code, env, _, stderr := runCLI(t, "", "release", "parse", p, "--json")
		if code != client.ExitOK || env["ok"] != true {
			t.Fatalf("offline local parse %s failed: code=%d stderr=%s", name, code, stderr)
		}
		parsed, ok := env["data"].(map[string]any)["parsed"].(map[string]any)
		if !ok {
			t.Fatalf("missing parsed payload for %s: %+v", name, env)
		}
		localParsed[name] = parsed

		// --local flag remains accepted for backwards compatibility.
		code, _, _, stderr = runCLI(t, "", "release", "parse", p, "--local", "--json")
		if code != client.ExitOK {
			t.Fatalf("--local parse %s failed: code=%d stderr=%s", name, code, stderr)
		}
	}

	// Conflicting flags rejected.
	if code, _, _, _ := runCLI(t, "", "release", "parse", ipaPath, "--local", "--remote", "--json"); code != client.ExitUsage {
		t.Fatalf("--local --remote exit code = %d, want %d", code, client.ExitUsage)
	}

	// Corrupt IPA returns PARSE_ERROR (ExitUsage) without contacting network.
	corruptIPA := filepath.Join(dir, "Broken.ipa")
	_ = os.WriteFile(corruptIPA, []byte("not-a-zip"), 0o600)
	if code, _, _, stderr := runCLI(t, "", "release", "parse", corruptIPA, "--json"); code != client.ExitUsage || !strings.Contains(stderr, "PARSE_ERROR") {
		t.Fatalf("corrupt IPA: code=%d stderr=%s", code, stderr)
	}

	// Now start real server ParseAppInfo handler and verify --remote hits server
	// AND produces field-for-field parity with local default parsing.
	gin.SetMode(gin.TestMode)
	r := gin.New()
	var remoteHits atomic.Int32
	r.GET("/admin/api/upload-config", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true, "data": gin.H{"storage_type": "local"}})
	})
	r.POST("/admin/api/parse-app", func(c *gin.Context) {
		remoteHits.Add(1)
		handlers.ParseAppInfo()(c)
	})
	ts := httptest.NewServer(r)
	defer ts.Close()
	t.Setenv("AOTA_SERVER", ts.URL)
	t.Setenv("AOTA_TOKEN", "tok")

	// Default parse must still make 0 server requests even when server is configured.
	code, _, _, stderr := runCLI(t, "", "release", "parse", ipaPath, "--json")
	if code != client.ExitOK || remoteHits.Load() != 0 {
		t.Fatalf("default parse unexpectedly hit server: code=%d hits=%d stderr=%s", code, remoteHits.Load(), stderr)
	}

	for name, p := range map[string]string{"ipa": ipaPath, "apk": apkPath} {
		code, env, _, stderr := runCLI(t, "", "release", "parse", p, "--remote", "--json")
		if code != client.ExitOK {
			t.Fatalf("--remote parse %s failed: code=%d stderr=%s", name, code, stderr)
		}
		remoteParsed := env["data"].(map[string]any)["parsed"].(map[string]any)
		loc := localParsed[name]
		locJSON, _ := json.Marshal(loc)
		remJSON, _ := json.Marshal(remoteParsed)
		if string(locJSON) != string(remJSON) {
			t.Fatalf("%s local vs --remote parity mismatch:\nlocal:  %s\nremote: %s", name, locJSON, remJSON)
		}
	}
	if remoteHits.Load() != 2 {
		t.Fatalf("expected 2 --remote hits, got %d", remoteHits.Load())
	}
}

func TestReleaseResignWaitExponentialBackoff(t *testing.T) {
	t.Run("completes_fast_on_quick_resign", func(t *testing.T) {
		var resignAt atomic.Int64
		var polls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/admin/api/releases/rel_1/resign":
				resignAt.Store(time.Now().UnixNano())
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok": true,
					"data": map[string]any{
						"release_id": "rel_1", "variant_id": "var_1", "product_id": "prd_1",
						"version": "1.0.0", "build": 1, "status": "queued", "via": "lan_cache", "sha256": "oldsha",
					},
				})
			case "/admin/api/products/prd_1":
				polls.Add(1)
				sha := "oldsha"
				if time.Since(time.Unix(0, resignAt.Load())) >= 200*time.Millisecond {
					sha = "newsha1234567890"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok": true,
					"data": map[string]any{
						"product": map[string]any{"id": "prd_1", "slug": "demo"},
						"variants": []any{map[string]any{
							"id": "var_1", "platform": "ios",
							"releases": []any{map[string]any{"id": "rel_1", "sha256": sha}},
						}},
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		t.Setenv("AOTA_SERVER", srv.URL)
		t.Setenv("AOTA_TOKEN", "tok")
		t.Setenv("AOTA_CONFIG", filepath.Join(t.TempDir(), "cfg.json"))

		start := time.Now()
		code, env, _, stderr := runCLI(t, "", "release", "resign", "rel_1", "--wait", "--timeout", "10s", "--json")
		dur := time.Since(start)
		if code != client.ExitOK || env["data"].(map[string]any)["status"] != "resigned" {
			t.Fatalf("resign --wait failed: code=%d env=%v stderr=%s", code, env, stderr)
		}
		if dur > 1500*time.Millisecond {
			t.Fatalf("quick resign waited %v (expected ~300ms exponential backoff, not 3s fixed sleep)", dur)
		}
	})

	t.Run("respects_short_timeout_without_overshoot", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/admin/api/releases/rel_1/resign":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok": true,
					"data": map[string]any{
						"release_id": "rel_1", "variant_id": "var_1", "product_id": "prd_1",
						"version": "1.0.0", "build": 1, "status": "queued", "via": "server", "sha256": "oldsha",
					},
				})
			case "/admin/api/products/prd_1":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok": true,
					"data": map[string]any{
						"product": map[string]any{"id": "prd_1", "slug": "demo"},
						"variants": []any{map[string]any{
							"id": "var_1", "platform": "ios",
							"releases": []any{map[string]any{"id": "rel_1", "sha256": "oldsha"}},
						}},
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		t.Setenv("AOTA_SERVER", srv.URL)
		t.Setenv("AOTA_TOKEN", "tok")
		t.Setenv("AOTA_CONFIG", filepath.Join(t.TempDir(), "cfg.json"))

		start := time.Now()
		code, _, _, stderr := runCLI(t, "", "release", "resign", "rel_1", "--wait", "--timeout", "150ms", "--json")
		dur := time.Since(start)
		if code != client.ExitServer || !strings.Contains(stderr, "RESIGN_TIMEOUT") {
			t.Fatalf("expected RESIGN_TIMEOUT, got code=%d stderr=%s", code, stderr)
		}
		if dur > 600*time.Millisecond {
			t.Fatalf("timeout overshot: dur=%v, want ~150ms", dur)
		}
	})
}

func TestDoctorRunsChecksConcurrentlyWithDeterministicOrder(t *testing.T) {
	var ucHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(80 * time.Millisecond)
		switch r.URL.Path {
		case "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"status": "ok"}})
		case "/api/whoami":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"scope": "admin", "scopes": []string{"admin"}}})
		case "/admin/api/upload-config":
			ucHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"storage_type": "s3"}})
		case "/admin/api/apple/status":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"configured": true, "connected": true, "message": "ok"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("AOTA_SERVER", srv.URL)
	t.Setenv("AOTA_TOKEN", "tok")
	t.Setenv("AOTA_CONFIG", filepath.Join(t.TempDir(), "cfg.json"))

	start := time.Now()
	code, env, _, stderr := runCLI(t, "", "doctor", "--json")
	dur := time.Since(start)
	if code != client.ExitOK || env["data"].(map[string]any)["ok"] != true {
		t.Fatalf("doctor failed: code=%d env=%v stderr=%s", code, env, stderr)
	}
	if dur > 250*time.Millisecond {
		t.Fatalf("doctor took %v for 4x80ms endpoints; expected concurrent execution (~80-120ms)", dur)
	}
	if ucHits.Load() != 1 {
		t.Fatalf("upload-config hits = %d, want 1 (cached across LANCache + storage check)", ucHits.Load())
	}
	checks := env["data"].(map[string]any)["checks"].([]any)
	wantOrder := []string{"config.server", "config.token", "server.healthz", "auth.whoami", "upload.lan_cache", "server.storage", "apple.api"}
	if len(checks) != len(wantOrder) {
		t.Fatalf("checks len = %d, want %d: %v", len(checks), len(wantOrder), checks)
	}
	for i, want := range wantOrder {
		if got := checks[i].(map[string]any)["name"]; got != want {
			t.Fatalf("checks[%d].name = %v, want %q", i, got, want)
		}
	}
}

func TestReleasePublishParallelVariantCreationAndDeduplication(t *testing.T) {
	var varSeq atomic.Int32
	var inFlight, maxInFlight atomic.Int32
	var ucHits atomic.Int32
	var relSeq atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/admin/api/products/orbit":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"product": map[string]any{"id": "prd_1", "slug": "orbit", "name": "Orbit"}, "variants": []any{}}})
		case r.Method == http.MethodGet && r.URL.Path == "/admin/api/upload-config":
			ucHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"storage_type": "local", "upload_receipts": true}})
		case r.Method == http.MethodPost && r.URL.Path == "/admin/api/products/prd_1/variants":
			cur := inFlight.Add(1)
			for {
				old := maxInFlight.Load()
				if cur <= old || maxInFlight.CompareAndSwap(old, cur) {
					break
				}
			}
			time.Sleep(80 * time.Millisecond)
			inFlight.Add(-1)
			id := fmt.Sprintf("var_%d", varSeq.Add(1))
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			in["id"] = id
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"variant": in}})
		case r.URL.Path == "/admin/api/uploads":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"DIRECT_UPLOAD_UNAVAILABLE","message":"local"}}`))
		case r.URL.Path == "/upload" || r.URL.Path == "/smart-upload":
			_, _ = io.Copy(io.Discard, r.Body)
			id := fmt.Sprintf("rel_%d", relSeq.Add(1))
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"release": map[string]any{"id": id, "version": "1.0.0", "build": 1}, "urls": map[string]any{"page": "http://ota.example.com/products/orbit", "release_page": "http://ota.example.com/products/orbit?r=" + id}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	// 5 files targeting 4 distinct missing variants (two files share macos/arm64/dmg).
	files := []string{
		"Orbit-1.0.0-arm64.dmg",
		"Orbit-1.0.1-arm64.dmg",
		"Orbit-1.0.0-x64.dmg",
		"Orbit-1.0.0-x64.exe",
		"Orbit-1.0.0-x86_64.AppImage",
	}
	paths := make([]string, len(files))
	for i, n := range files {
		p := filepath.Join(dir, n)
		_ = os.WriteFile(p, []byte("payload-"+n), 0o600)
		paths[i] = p
	}

	t.Setenv("AOTA_SERVER", srv.URL)
	t.Setenv("AOTA_TOKEN", "tok")
	t.Setenv("AOTA_CONFIG", filepath.Join(dir, "cfg.json"))

	args := append([]string{"release", "publish", "--product", "orbit", "--create-missing", "--json"}, paths...)
	start := time.Now()
	code, env, _, stderr := runCLI(t, "", args...)
	dur := time.Since(start)
	if code != client.ExitOK {
		t.Fatalf("publish failed: code=%d stderr=%s", code, stderr)
	}
	if varSeq.Load() != 4 {
		t.Fatalf("variants created = %d, want 4 (duplicate macos/arm64/dmg must be deduplicated)", varSeq.Load())
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("expected concurrent CreateVariant calls, maxInFlight=%d", maxInFlight.Load())
	}
	if ucHits.Load() != 1 {
		t.Fatalf("upload-config hits = %d, want 1", ucHits.Load())
	}
	if dur > 280*time.Millisecond {
		t.Fatalf("publish took %v; expected concurrent variant creation (~80ms instead of 320ms)", dur)
	}
	results := env["data"].(map[string]any)["results"].([]any)
	r0, r1 := results[0].(map[string]any), results[1].(map[string]any)
	if r0["variant_id"] != r1["variant_id"] || r0["variant_created"] != true || r1["variant_created"] != false {
		t.Fatalf("shared missing variant metadata mismatch: r0=%v r1=%v", r0, r1)
	}
}

func TestDeviceRegisterAllUnregisteredPaginatesHugeAccount(t *testing.T) {
	const totalDevices = 2350
	var pages []int
	var mu sync.Mutex
	var gotIDs []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/admin/api/ios_devices":
			offset := 0
			_, _ = fmt.Sscanf(r.URL.Query().Get("offset"), "%d", &offset)
			mu.Lock()
			pages = append(pages, offset)
			mu.Unlock()
			items := make([]map[string]any, 0, 1000)
			for i := offset; i < totalDevices && len(items) < 1000; i++ {
				items = append(items, map[string]any{
					"id":               fmt.Sprintf("dev_%04d", i),
					"udid":             fmt.Sprintf("UDID%04d", i),
					"apple_registered": false,
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"items": items, "total": totalDevices}})
		case "/admin/api/devices/register-apple":
			var body struct {
				DeviceIDs []string `json:"device_ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotIDs = body.DeviceIDs
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"success_count": len(body.DeviceIDs), "fail_count": 0, "results": []any{}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("AOTA_SERVER", srv.URL)
	t.Setenv("AOTA_TOKEN", "tok")
	t.Setenv("AOTA_CONFIG", filepath.Join(t.TempDir(), "cfg.json"))

	// Also pass an overlapping positional ID to confirm deduplication.
	code, _, _, stderr := runCLI(t, "", "device", "register", "dev_0000", "--all-unregistered", "--json")
	if code != client.ExitOK {
		t.Fatalf("device register failed: code=%d stderr=%s", code, stderr)
	}
	if len(pages) != 3 || pages[0] != 0 || pages[1] != 1000 || pages[2] != 2000 {
		t.Fatalf("expected 3 paginated fetches [0 1000 2000], got %v", pages)
	}
	if len(gotIDs) != totalDevices {
		t.Fatalf("registered %d devices, want all %d", len(gotIDs), totalDevices)
	}
}

// TestHarshCLIBenchmarks measures local parse latency on 100MB synthetic .ipa
// and .apk packages when AOTA_RUN_HARSH_BENCH=1 is set.
func TestHarshCLIBenchmarks(t *testing.T) {
	if os.Getenv("AOTA_RUN_HARSH_BENCH") != "1" {
		t.Skip("set AOTA_RUN_HARSH_BENCH=1 to run harsh CLI benchmarks")
	}
	dir := t.TempDir()
	ipaPath := makeTestIPA(t, dir, "BigApp-2.4.0.ipa", 100)
	apkPath := makeTestAPK(t, dir, "BigApp-2.4.0.apk", 100)

	t.Setenv("AOTA_SERVER", "")
	t.Setenv("AOTA_TOKEN", "")
	t.Setenv("AOTA_CONFIG", filepath.Join(dir, "cfg.json"))

	for name, p := range map[string]string{"IPA_100MB": ipaPath, "APK_100MB": apkPath} {
		start := time.Now()
		code, _, _, stderr := runCLI(t, "", "release", "parse", p, "--json")
		dur := time.Since(start)
		if code != client.ExitOK {
			t.Fatalf("parse %s failed: %d %s", name, code, stderr)
		}
		t.Logf("[LOCAL_PARSE_%s] dur=%v (0 bytes network)", name, dur)
	}
}
