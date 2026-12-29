package handlers

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Ahua9527/AOTA/internal/apple"
	"github.com/Ahua9527/AOTA/internal/config"
	s3client "github.com/Ahua9527/AOTA/internal/s3"
	"github.com/Ahua9527/AOTA/internal/store"
)

func signingTestConfig(root string) *config.Config {
	cfg := config.Default()
	cfg.Server.SigningDir = root
	return cfg
}

func TestPrepareSignedReleasePolicyValidation(t *testing.T) {
	ctx := context.Background()
	db := openEventsTestDB(t)
	tmp := t.TempDir()
	pkgPath := filepath.Join(tmp, "app.dmg")
	original := []byte("unsigned macOS payload")
	if err := os.WriteFile(pkgPath, original, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, root := range []string{"", filepath.Join(tmp, "does-not-exist")} {
		signed, notarized, err := prepareSignedRelease(ctx, db, signingTestConfig(root), "var_12345678", "macos", pkgPath, store.SystemSettings{})
		if err != nil || signed || notarized {
			t.Fatalf("root %q: got signed=%v notarized=%v err=%v, want unchanged pass-through", root, signed, notarized, err)
		}
		got, err := os.ReadFile(pkgPath)
		if err != nil || !bytes.Equal(got, original) {
			t.Fatalf("root %q: package bytes changed: %q, %v", root, got, err)
		}
	}
}

func TestDetectMacNotarization(t *testing.T) {
	t.Run("zip app ticket", func(t *testing.T) {
		filename := filepath.Join(t.TempDir(), "app.zip")
		file, err := os.Create(filename)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(file)
		w, err := zw.Create("Example.app/Contents/CodeResources")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte("s8ch stapled ticket"))
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
		if !detectMacNotarization(filename) {
			t.Fatal("stapled app ticket was not detected")
		}
	})

	t.Run("pkg ticket trailer", func(t *testing.T) {
		filename := filepath.Join(t.TempDir(), "app.pkg")
		const ticketSize = 20
		data := make([]byte, 64+16+ticketSize+16)
		terminator := len(data) - 16 - ticketSize - 16
		copy(data[terminator:], []byte("t8lr"))
		binary.LittleEndian.PutUint16(data[terminator+4:], 1)
		binary.LittleEndian.PutUint16(data[terminator+6:], 1)
		copy(data[terminator+16:], []byte("s8ch stapled ticket"))
		trailer := len(data) - 16
		copy(data[trailer:], []byte("t8lr"))
		binary.LittleEndian.PutUint16(data[trailer+4:], 1)
		binary.LittleEndian.PutUint16(data[trailer+6:], 2)
		binary.LittleEndian.PutUint32(data[trailer+8:], ticketSize)
		if err := os.WriteFile(filename, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if !detectMacNotarization(filename) {
			t.Fatal("stapled package ticket was not detected")
		}
	})

	t.Run("dmg ticket slot", func(t *testing.T) {
		filename := filepath.Join(t.TempDir(), "app.dmg")
		signatureOffset := 64
		ticket := []byte("s8ch stapled ticket")
		blobSize := 8 + len(ticket)
		signatureSize := 12 + 8 + blobSize
		totalSize := signatureOffset + signatureSize + dmgKolySize
		data := make([]byte, totalSize)
		binary.BigEndian.PutUint32(data[signatureOffset:], codeSignatureSuperBlobMagic)
		binary.BigEndian.PutUint32(data[signatureOffset+4:], uint32(signatureSize))
		binary.BigEndian.PutUint32(data[signatureOffset+8:], 1)
		binary.BigEndian.PutUint32(data[signatureOffset+12:], notarizationTicketSlot)
		binary.BigEndian.PutUint32(data[signatureOffset+16:], 20)
		binary.BigEndian.PutUint32(data[signatureOffset+20:], codeSignatureBlobWrapperMagic)
		binary.BigEndian.PutUint32(data[signatureOffset+24:], uint32(blobSize))
		copy(data[signatureOffset+28:], ticket)
		footer := data[len(data)-dmgKolySize:]
		copy(footer, []byte("koly"))
		binary.BigEndian.PutUint64(footer[dmgCodeSignatureOffset:], uint64(signatureOffset))
		binary.BigEndian.PutUint64(footer[dmgCodeSignatureSize:], uint64(signatureSize))
		if err := os.WriteFile(filename, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if !detectMacNotarization(filename) {
			t.Fatal("stapled disk image ticket was not detected")
		}
	})

	t.Run("ordinary code resources are not a ticket", func(t *testing.T) {
		filename := filepath.Join(t.TempDir(), "app.zip")
		file, err := os.Create(filename)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(file)
		w, err := zw.Create("Example.app/Contents/CodeResources")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte("bplist00 ordinary code resources"))
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
		if detectMacNotarization(filename) {
			t.Fatal("ordinary code resources were misclassified as a ticket")
		}
	})
}

func TestDockerfileSigningRuntimeUID(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	text := string(data)
	if !strings.Contains(text, "-u 10001 appuser") {
		t.Fatal("Dockerfile must run runtime user with UID 10001 for signing mounts")
	}
	if !strings.Contains(text, "/opt/aota-signing/apksigner.jar") {
		t.Fatal("Dockerfile must install apksigner.jar at /opt/aota-signing/apksigner.jar")
	}
}

func TestSigningSecretsSealAndStage(t *testing.T) {
	if _, err := sealSigningSecret(nil, teamSigningScope, "developer-id.p12", []byte("x")); err != errNoSecretKey {
		t.Fatalf("sealing without AOTA_SECRET_KEY: got %v, want errNoSecretKey", err)
	}
	key := []byte("0123456789abcdef0123456789abcdef")
	seal := func(scope, name, data string) store.SigningSecret {
		sealed, err := sealSigningSecret(key, scope, name, []byte(data))
		if err != nil {
			t.Fatal(err)
		}
		return store.SigningSecret{Scope: scope, Name: name, Ciphertext: sealed}
	}
	swapped := seal("var_a", "key-password", "pw")
	swapped.Scope = "var_b"
	if _, err := openSigningSecret(key, swapped); err == nil {
		t.Fatal("ciphertext moved to another scope must not decrypt")
	}
	dir := filepath.Join(t.TempDir(), "materials")
	secrets := []store.SigningSecret{
		seal(teamSigningScope, "ios-distribution.p12", "p12"),
		seal(teamSigningScope, "developer-id.p12", "mac"),
		seal("var_a", "profiles/com.example.app.mobileprovision", "profile"),
	}
	if err := writeSigningMaterials(dir, key, "ios", secrets); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"distribution.p12": "p12", "profiles/com.example.app.mobileprovision": "profile"} {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
			t.Fatalf("%s: got %q, %v; want %q", name, got, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "developer-id.p12")); !os.IsNotExist(err) {
		t.Fatal("macOS identity must not be staged for an iOS signing job")
	}
	if validSigningSecretName("var_a", "profiles/../x.mobileprovision") || validSigningSecretName(teamSigningScope, "android.keystore") {
		t.Fatal("secret names outside the allowlist must be rejected")
	}
}

// A stored Ad Hoc profile is reused only while it lists every enabled Apple
// device; otherwise devices registered after it was made could never install.
func TestProfileListsDevicesRequiresEveryEnabledDevice(t *testing.T) {
	profile := []byte(`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict>` +
		`<key>ProvisionedDevices</key><array><string>00008110-000A1B2C3D4E5F6A</string></array></dict></plist>`)
	device := func(udid string) apple.Device {
		var d apple.Device
		d.Attributes.UDID = udid
		return d
	}
	if !profileListsDevices(profile, []apple.Device{device("00008110-000a1b2c3d4e5f6a")}) {
		t.Fatal("a profile listing the only enabled device must be reused, whatever the UDID case")
	}
	if profileListsDevices(profile, []apple.Device{device("00008110-000A1B2C3D4E5F6A"), device("00008120-00112233445566AA")}) {
		t.Fatal("a profile missing a newly registered device must be replaced")
	}
}

func TestDefaultIOSSigningPolicyAndOptOut(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openEventsTestDB(t)
	key := make([]byte, 32)

	prod := store.Product{ID: "prd_ios_def", Slug: "cinenote", Name: "CineNote", Published: true}
	vIOS := store.Variant{ID: "var_ios_def", ProductID: prod.ID, Platform: "ios", Identifier: "com.qhdlab.cinenote", Published: true}
	vAndroid := store.Variant{ID: "var_and_def", ProductID: prod.ID, Platform: "android", Identifier: "com.qhdlab.cinenote", Published: true}
	rel := store.Release{ID: "rel_ios_def", VariantID: vIOS.ID, Version: "0.1", Build: 1, StoragePath: "s3://uploads/cinenote.ipa", SHA256: strings.Repeat("a", 64), SizeBytes: 1024}
	prof := store.ProvisioningProfile{ReleaseID: rel.ID, ProfileType: "ad-hoc", ProvisionedDevices: `["00008110-OLD"]`}
	for _, rec := range []any{&prod, &vIOS, &vAndroid, &rel, &prof} {
		if err := db.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
	}

	// 1. Before any team iOS identity is stored, iOS variants do not auto-enable signing.
	if src, err := findSigningSource(db, "", vIOS.ID, "ios"); err != nil || src != nil {
		t.Fatalf("without team cert: got src=%+v err=%v, want nil, nil", src, err)
	}
	if rels, err := releasesMissingDevices(db, []string{"00008110-NEW"}); err != nil || len(rels) != 0 {
		t.Fatalf("without team cert: expected 0 releases to re-sign, got %d (%v)", len(rels), err)
	}

	// 2. Once a team iOS distribution identity is stored, all iOS variants default to enabled.
	if _, err := saveSigningSecret(db, key, teamSigningScope, generatedIOSIdentity, []byte("pem")); err != nil {
		t.Fatal(err)
	}
	src, err := findSigningSource(db, "", vIOS.ID, "ios")
	if err != nil || src == nil || !src.fromDB || src.policy.Identifier != "com.qhdlab.cinenote" {
		t.Fatalf("default iOS signing: got src=%+v err=%v", src, err)
	}
	// Non-iOS variants must not auto-enable.
	if src, err := findSigningSource(db, "", vAndroid.ID, "android"); err != nil || src != nil {
		t.Fatalf("android must not auto-enable: got src=%+v err=%v", src, err)
	}
	// Auto re-sign must include the default-on iOS variant's release.
	rels, err := releasesMissingDevices(db, []string{"00008110-NEW"})
	if err != nil || len(rels) != 1 || rels[0].ID != rel.ID {
		t.Fatalf("expected default-on iOS release %s in re-sign queue, got %+v (%v)", rel.ID, rels, err)
	}

	// AdminGetVariantSigning reports enabled=true, default=true.
	r := gin.New()
	r.GET("/variants/:variantID/signing", AdminGetVariantSigning(db))
	r.PUT("/variants/:variantID/signing", AdminPutVariantSigning(db))
	r.DELETE("/variants/:variantID/signing", AdminDeleteVariantSigning(db))

	call := func(method, path, body string) map[string]any {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s returned %d: %s", method, path, w.Code, w.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode %s: %v", w.Body.String(), err)
		}
		return out["data"].(map[string]any)
	}

	data := call(http.MethodGet, "/variants/"+vIOS.ID+"/signing", "")
	if data["enabled"] != true || data["default"] != true {
		t.Fatalf("expected enabled=true default=true, got %+v", data)
	}

	// 3. Explicit DELETE opts this iOS variant out (Disabled=true) and stops re-signing it.
	data = call(http.MethodDelete, "/variants/"+vIOS.ID+"/signing", "")
	if data["enabled"] != false {
		t.Fatalf("expected enabled=false after DELETE, got %+v", data)
	}
	if src, err := findSigningSource(db, "", vIOS.ID, "ios"); err != nil || src != nil {
		t.Fatalf("disabled iOS variant must not sign: got src=%+v err=%v", src, err)
	}
	if rels, err := releasesMissingDevices(db, []string{"00008110-NEW"}); err != nil || len(rels) != 0 {
		t.Fatalf("disabled iOS variant must not re-sign, got %+v (%v)", rels, err)
	}
	data = call(http.MethodGet, "/variants/"+vIOS.ID+"/signing", "")
	if data["enabled"] != false || data["default"] != false {
		t.Fatalf("expected enabled=false default=false after opt-out, got %+v", data)
	}

	// 4. Explicit PUT re-enables with a locked bundle ID.
	data = call(http.MethodPut, "/variants/"+vIOS.ID+"/signing", `{"identifier":"com.qhdlab.cinenote"}`)
	if data["enabled"] != true || data["default"] != false {
		t.Fatalf("expected enabled=true default=false after PUT, got %+v", data)
	}
	if rels, err := releasesMissingDevices(db, []string{"00008110-NEW"}); err != nil || len(rels) != 1 {
		t.Fatalf("re-enabled iOS variant must re-sign, got %+v (%v)", rels, err)
	}
}

func TestReadIPABundlesInfersIdentifierWhenEmpty(t *testing.T) {
	ipa := filepath.Join(t.TempDir(), "sample.ipa")
	f, err := os.Create(ipa)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	add := func(name, content string) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	add("Payload/App.app/Info.plist", `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>CFBundleIdentifier</key><string>com.qhdlab.cinenote</string><key>CFBundleExecutable</key><string>App</string></dict></plist>`)
	add("Payload/App.app/App", "bin")
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	bundles, mainID, err := readIPABundles(ipa, "")
	if err != nil || mainID != "com.qhdlab.cinenote" || len(bundles) != 1 {
		t.Fatalf("infer main bundle ID: got bundles=%d mainID=%q err=%v", len(bundles), mainID, err)
	}
	if _, _, err := readIPABundles(ipa, "com.other.app"); err == nil {
		t.Fatal("expected mismatch error when explicit policy identifier differs")
	}
}

func TestManualIOSResignEndpointAndPermissions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openEventsTestDB(t)
	cfg := config.Default()
	cfg.Server.SecretKey = make([]byte, 32)
	cfg.Server.LANCache.Origin = "https://lan-ota.example.com"

	prod := store.Product{ID: "prd_resign", Slug: "cinenote", Name: "CineNote", Published: true}
	vIOS := store.Variant{ID: "var_resign_ios", ProductID: prod.ID, Platform: "ios", Identifier: "com.qhdlab.cinenote", Published: true}
	vAnd := store.Variant{ID: "var_resign_and", ProductID: prod.ID, Platform: "android", Identifier: "com.qhdlab.cinenote", Published: true}
	relIOS := store.Release{ID: "rel_resign_ios", VariantID: vIOS.ID, Version: "0.1", Build: 3, StoragePath: "s3://uploads/cinenote.ipa", SHA256: strings.Repeat("b", 64), SizeBytes: 2048}
	relLANOnly := store.Release{ID: "rel_resign_lan", VariantID: vIOS.ID, Version: "0.1", Build: 4, StoragePath: "s3://uploads/cinenote4.ipa", SHA256: strings.Repeat("c", 64), SizeBytes: 2048, LANOnly: true}
	relAnd := store.Release{ID: "rel_resign_and", VariantID: vAnd.ID, Version: "0.1", Build: 1, StoragePath: "s3://uploads/cinenote.apk", SHA256: strings.Repeat("d", 64), SizeBytes: 2048}
	for _, rec := range []any{&prod, &vIOS, &vAnd, &relIOS, &relLANOnly, &relAnd} {
		if err := db.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		lanResign.Lock()
		delete(lanResign.jobs, relIOS.ID)
		delete(lanResign.jobs, relLANOnly.ID)
		lanResign.Unlock()
	})

	r := gin.New()
	r.POST("/releases/:releaseID/resign", AdminResignRelease(db, cfg))
	post := func(releaseID, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/releases/"+releaseID+"/resign", strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		r.ServeHTTP(w, req)
		return w
	}

	// 1. Non-iOS release is rejected with 400.
	if w := post(relAnd.ID, `{}`); w.Code != http.StatusBadRequest {
		t.Fatalf("android resign: got %d (%s), want 400", w.Code, w.Body.String())
	}

	// 2. Without team iOS cert or variant signing policy -> 422 SIGNING_NOT_CONFIGURED.
	if w := post(relIOS.ID, `{}`); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unconfigured signing: got %d (%s), want 422", w.Code, w.Body.String())
	}

	// 3. Configure team iOS identity -> default-on signing queues S3 release on lan_cache.
	if _, err := saveSigningSecret(db, cfg.Server.SecretKey, teamSigningScope, generatedIOSIdentity, []byte("pem")); err != nil {
		t.Fatal(err)
	}
	w := post(relIOS.ID, `{}`)
	if w.Code != http.StatusOK {
		t.Fatalf("manual resign via lan_cache: got %d (%s), want 200", w.Code, w.Body.String())
	}
	var resp struct {
		OK   bool               `json:"ok"`
		Data ManualResignResult `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || !resp.OK {
		t.Fatalf("decode response: %v (%s)", err, w.Body.String())
	}
	if resp.Data.Status != "queued" || resp.Data.Via != "lan_cache" || resp.Data.ReleaseID != relIOS.ID {
		t.Fatalf("unexpected resign result: %+v", resp.Data)
	}
	wantPage := "http://example.com/products/cinenote"
	wantRelease := wantPage + "?r=" + relIOS.ID
	if resp.Data.PageURL != wantPage || resp.Data.ReleaseURL != wantRelease {
		t.Fatalf("unexpected resign install URLs: %+v", resp.Data)
	}
	if strings.Contains(w.Body.String(), "/d/") || strings.Contains(w.Body.String(), "itms-services://") || strings.Contains(w.Body.String(), "manifest.plist") {
		t.Fatalf("resign response must not contain direct links: %s", w.Body.String())
	}
	lanResign.Lock()
	_, queued := lanResign.jobs[relIOS.ID]
	lanResign.Unlock()
	if !queued {
		t.Fatal("expected release to be queued in lanResign.jobs")
	}

	// 4. LAN-only build cannot bypass the office cache (409 LAN_ONLY).
	if w := post(relLANOnly.ID, `{"no_lan_cache":true}`); w.Code != http.StatusConflict {
		t.Fatalf("lan_only with no_lan_cache: got %d (%s), want 409", w.Code, w.Body.String())
	}

	// 5. Explicitly disabled iOS variant refuses re-signing (422).
	if err := db.Save(&store.SigningPolicy{VariantID: vIOS.ID, Disabled: true}).Error; err != nil {
		t.Fatal(err)
	}
	if w := post(relIOS.ID, `{}`); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("disabled signing: got %d (%s), want 422", w.Code, w.Body.String())
	}
}

func makeStapledDMGBytes(totalSize int) []byte {
	data := make([]byte, totalSize)
	ticket := []byte("s8ch stapled dmg ticket")
	blobSize := 8 + len(ticket)
	signatureSize := 12 + 8 + blobSize
	signatureOffset := totalSize - dmgKolySize - signatureSize
	binary.BigEndian.PutUint32(data[signatureOffset:], codeSignatureSuperBlobMagic)
	binary.BigEndian.PutUint32(data[signatureOffset+4:], uint32(signatureSize))
	binary.BigEndian.PutUint32(data[signatureOffset+8:], 1)
	binary.BigEndian.PutUint32(data[signatureOffset+12:], notarizationTicketSlot)
	binary.BigEndian.PutUint32(data[signatureOffset+16:], 20)
	binary.BigEndian.PutUint32(data[signatureOffset+20:], codeSignatureBlobWrapperMagic)
	binary.BigEndian.PutUint32(data[signatureOffset+24:], uint32(blobSize))
	copy(data[signatureOffset+28:], ticket)
	footer := data[len(data)-dmgKolySize:]
	copy(footer, []byte("koly"))
	binary.BigEndian.PutUint64(footer[dmgCodeSignatureOffset:], uint64(signatureOffset))
	binary.BigEndian.PutUint64(footer[dmgCodeSignatureSize:], uint64(signatureSize))
	return data
}

func makeStapledPKGBytes(totalSize int) []byte {
	const ticketSize = 20
	data := make([]byte, totalSize)
	terminator := len(data) - 16 - ticketSize - 16
	copy(data[terminator:], []byte("t8lr"))
	binary.LittleEndian.PutUint16(data[terminator+4:], 1)
	binary.LittleEndian.PutUint16(data[terminator+6:], 1)
	copy(data[terminator+16:], []byte("s8ch stapled ticket!"))
	trailer := len(data) - 16
	copy(data[trailer:], []byte("t8lr"))
	binary.LittleEndian.PutUint16(data[trailer+4:], 1)
	binary.LittleEndian.PutUint16(data[trailer+6:], 2)
	binary.LittleEndian.PutUint32(data[trailer+8:], ticketSize)
	return data
}

func serveStaticRangeObject(t *testing.T, data []byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.Header().Set("Accept-Ranges", "bytes")
			w.WriteHeader(http.StatusOK)
			return
		}
		rng := r.Header.Get("Range")
		if strings.HasPrefix(rng, "bytes=") {
			parts := strings.SplitN(strings.TrimPrefix(rng, "bytes="), "-", 2)
			s, _ := strconv.Atoi(parts[0])
			e, _ := strconv.Atoi(parts[1])
			if e >= len(data) {
				e = len(data) - 1
			}
			slice := data[s : e+1]
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", s, e, len(data)))
			w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(slice)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestDetectMacNotarizationReaderAtS3Range(t *testing.T) {
	t.Run("16MB S3 DMG inspects in 1 tail Range request", func(t *testing.T) {
		dmg := makeStapledDMGBytes(16 << 20)
		srv := serveStaticRangeObject(t, dmg)
		cloud := s3client.NewClient(srv.URL, "bucket", "ak", "sk")

		ra, err := s3client.NewRangeReaderAt(context.Background(), cloud, "uploads/app.dmg", int64(len(dmg)))
		if err != nil {
			t.Fatal(err)
		}
		if !detectMacNotarizationReaderAt(".dmg", ra, ra.Size()) {
			t.Fatal("expected stapled S3 DMG to be detected as notarized")
		}
		if ra.Requests() != 1 || ra.BytesFetched() != s3client.DefaultRangeBlockSize {
			t.Fatalf("expected 1 Range request of %d bytes, got reqs=%d bytes=%d",
				s3client.DefaultRangeBlockSize, ra.Requests(), ra.BytesFetched())
		}
	})

	t.Run("16MB S3 PKG inspects in 1 tail Range request", func(t *testing.T) {
		pkg := makeStapledPKGBytes(16 << 20)
		srv := serveStaticRangeObject(t, pkg)
		cloud := s3client.NewClient(srv.URL, "bucket", "ak", "sk")

		ra, err := s3client.NewRangeReaderAt(context.Background(), cloud, "uploads/app.pkg", int64(len(pkg)))
		if err != nil {
			t.Fatal(err)
		}
		if !detectMacNotarizationReaderAt(".pkg", ra, ra.Size()) {
			t.Fatal("expected stapled S3 PKG to be detected as notarized")
		}
		if ra.Requests() != 1 || ra.BytesFetched() != s3client.DefaultRangeBlockSize {
			t.Fatalf("expected 1 Range request of %d bytes, got reqs=%d bytes=%d",
				s3client.DefaultRangeBlockSize, ra.Requests(), ra.BytesFetched())
		}
	})

	t.Run("8MB S3 ZIP inspects via Range without full download", func(t *testing.T) {
		var raw bytes.Buffer
		zw := zip.NewWriter(&raw)
		w, _ := zw.Create("Demo.app/Contents/CodeResources")
		_, _ = w.Write([]byte("s8ch stapled zip ticket"))
		hw, _ := zw.CreateHeader(&zip.FileHeader{Name: "Demo.app/Contents/MacOS/Demo", Method: zip.Store})
		_, _ = hw.Write(make([]byte, 8<<20))
		_ = zw.Close()
		zipData := raw.Bytes()

		srv := serveStaticRangeObject(t, zipData)
		cloud := s3client.NewClient(srv.URL, "bucket", "ak", "sk")

		ra, err := s3client.NewRangeReaderAt(context.Background(), cloud, "uploads/app.zip", int64(len(zipData)))
		if err != nil {
			t.Fatal(err)
		}
		if !detectMacNotarizationReaderAt(".zip", ra, ra.Size()) {
			t.Fatal("expected stapled S3 ZIP to be detected as notarized")
		}
		if ra.BytesFetched() >= 1<<20 {
			t.Fatalf("expected < 1 MiB fetched for 8 MiB ZIP, got %d bytes", ra.BytesFetched())
		}
	})

	t.Run("unnotarized DMG returns false", func(t *testing.T) {
		plain := make([]byte, 2048)
		if detectMacNotarizationReaderAt(".dmg", bytes.NewReader(plain), int64(len(plain))) {
			t.Fatal("plain bytes must not be classified as notarized")
		}
	})
}

func makeTestSelfSignedCert(t *testing.T) *x509.Certificate {
	t.Helper()
	pk, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "Test Dist"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &pk.PublicKey, pk)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func makeTestApplePEM(t *testing.T) string {
	t.Helper()
	pk, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(pk)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

type testAppleTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (rt *testAppleTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == "api.appstoreconnect.apple.com" {
		clone := req.Clone(req.Context())
		clone.URL.Scheme = rt.target.Scheme
		clone.URL.Host = rt.target.Host
		clone.Host = rt.target.Host
		return rt.base.RoundTrip(clone)
	}
	return rt.base.RoundTrip(req)
}

func TestAdHocProfileFetcherAsyncDeleteAndGenerationGuard(t *testing.T) {
	resetAppleClientCache()
	t.Cleanup(resetAppleClientCache)

	cert := makeTestSelfSignedCert(t)
	certB64 := base64.StdEncoding.EncodeToString(cert.Raw)
	profileB64 := base64.StdEncoding.EncodeToString([]byte("mock-mobileprovision"))

	var mu sync.Mutex
	var deleted []string
	var profileSeq atomic.Int64
	deleteCh := make(chan string, 16)
	var deleteDelay time.Duration

	appleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/devices":
			_, _ = w.Write([]byte(`{"data":[{"id":"D1","attributes":{"udid":"00008140-AAA","deviceClass":"IPHONE"}}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/certificates":
			_, _ = w.Write([]byte(`{"data":[{"id":"CERT1","attributes":{"certificateType":"DISTRIBUTION","certificateContent":"` + certB64 + `"}}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/bundleIds":
			_, _ = w.Write([]byte(`{"data":[{"id":"BID1","attributes":{"identifier":"com.example.async"}}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/profiles":
			id := fmt.Sprintf("P_NEW_%d", profileSeq.Add(1))
			_, _ = w.Write([]byte(`{"data":{"id":"` + id + `","attributes":{"profileContent":"` + profileB64 + `"}}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/bundleIds/BID1/profiles":
			_, _ = w.Write([]byte(`{"data":[` +
				`{"id":"P_OLD_1","attributes":{"name":"AOTA 20260101000001 com.example.async","profileType":"IOS_APP_ADHOC"}},` +
				`{"id":"P_OLD_2","attributes":{"name":"AOTA 20260101000002 com.example.async","profileType":"IOS_APP_ADHOC"}},` +
				`{"id":"P_OLD_3","attributes":{"name":"AOTA 20260101000003 com.example.async","profileType":"IOS_APP_ADHOC"}},` +
				`{"id":"P_EXT","attributes":{"name":"Manual Xcode Profile","profileType":"IOS_APP_ADHOC"}},` +
				`{"id":"P_NEW_1","attributes":{"name":"AOTA 20260101000009 com.example.async","profileType":"IOS_APP_ADHOC"}}` +
				`]}`))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/profiles/"):
			mu.Lock()
			d := deleteDelay
			mu.Unlock()
			if d > 0 {
				time.Sleep(d)
			}
			id := strings.TrimPrefix(r.URL.Path, "/v1/profiles/")
			mu.Lock()
			deleted = append(deleted, id)
			mu.Unlock()
			deleteCh <- id
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer appleSrv.Close()

	u, _ := url.Parse(appleSrv.URL)
	origTransport := http.DefaultTransport
	http.DefaultTransport = &testAppleTransport{target: u, base: appleSrv.Client().Transport}
	defer func() { http.DefaultTransport = origTransport }()

	db := openEventsTestDB(t)
	key := make([]byte, 32)
	settings := store.SystemSettings{
		AppleKeyID:      "K_ASYNC",
		AppleIssuerID:   "ISS_ASYNC",
		ApplePrivateKey: makeTestApplePEM(t),
		AppleTeamID:     "TEAM_ASYNC",
	}

	// Non-serverless mode: returns immediately while deleting 3 old AOTA profiles in background.
	mu.Lock()
	deleteDelay = 40 * time.Millisecond
	mu.Unlock()

	t0 := time.Now()
	fetcher := adHocProfileFetcherWithOptions(db, key, settings, "var_async", false)
	content, err := fetcher("com.example.async", cert, nil)
	elapsed := time.Since(t0)
	if err != nil || string(content) != "mock-mobileprovision" {
		t.Fatalf("async fetch failed: content=%q err=%v", content, err)
	}
	// 3 serial 40ms DELETEs would take >=120ms synchronously; async must return much faster.
	if elapsed >= 100*time.Millisecond {
		t.Fatalf("expected async profile issuance to return before slow DELETEs, took %v", elapsed)
	}
	for i := 0; i < 3; i++ {
		select {
		case <-deleteCh:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for async profile deletion #%d", i+1)
		}
	}
	mu.Lock()
	gotDeleted := append([]string(nil), deleted...)
	deleted = nil
	deleteDelay = 0
	mu.Unlock()
	if strings.Join(gotDeleted, ",") != "P_OLD_1,P_OLD_2,P_OLD_3" {
		t.Fatalf("unexpected async deleted profiles: %v", gotDeleted)
	}

	// Generation guard: an older generation must immediately abort without deleting anything.
	oldGen := nextBundleProfileGen("BID1")
	_ = nextBundleProfileGen("BID1") // simulate newer profile creation starting
	client, err := getCachedAppleClient(settings.AppleKeyID, settings.AppleIssuerID, settings.ApplePrivateKey, settings.AppleTeamID)
	if err != nil {
		t.Fatal(err)
	}
	deleteOldAOTAProfilesWithTimeout(client, "BID1", "P_NEW_1", oldGen, time.Second)
	mu.Lock()
	if len(deleted) != 0 {
		mu.Unlock()
		t.Fatalf("superseded generation must not delete any profiles, deleted=%v", deleted)
	}
	mu.Unlock()

	// Serverless mode (syncDelete=true): deletes synchronously before returning.
	fetcherSync := adHocProfileFetcherWithOptions(db, key, settings, "var_sync", true)
	if _, err := fetcherSync("com.example.async", cert, nil); err != nil {
		t.Fatalf("sync fetch failed: %v", err)
	}
	mu.Lock()
	syncCount := len(deleted)
	mu.Unlock()
	if syncCount < 3 {
		t.Fatalf("expected synchronous deletion of old AOTA profiles in serverless mode, got %d", syncCount)
	}
}
