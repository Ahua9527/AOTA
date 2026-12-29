package handlers

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	mathrand "math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"howett.net/plist"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

func buildTestInfoPlist(bundleID, executable string) []byte {
	return []byte(fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleIdentifier</key><string>%s</string>
<key>CFBundleExecutable</key><string>%s</string>
<key>CFBundleShortVersionString</key><string>1.0.0</string>
<key>CFBundleVersion</key><string>1</string>
</dict></plist>`, bundleID, executable))
}

func buildTestMobileProvision(t *testing.T, bundleID string, certDER []byte, udids []string, expiration time.Time) []byte {
	t.Helper()
	profile := map[string]any{
		"Name":                  "AOTA Test AdHoc " + bundleID,
		"UUID":                  "11111111-2222-3333-4444-555555555555",
		"AppIDName":             "Test App",
		"TeamName":              "Test Team",
		"TeamIdentifier":        []string{"TEAM123456"},
		"CreationDate":          time.Now().Add(-time.Hour).UTC(),
		"ExpirationDate":        expiration.UTC(),
		"ProvisionedDevices":    udids,
		"DeveloperCertificates": [][]byte{certDER},
		"Entitlements": map[string]any{
			"application-identifier": "TEAM123456." + bundleID,
			"get-task-allow":         false,
		},
	}
	raw, err := plist.Marshal(profile, plist.XMLFormat)
	if err != nil {
		t.Fatalf("marshal mobileprovision plist: %v", err)
	}
	// Wrap in CMS-like bytes; extractPlistFromCMS locates <?xml ... </plist>.
	var out bytes.Buffer
	out.Write([]byte{0x30, 0x82, 0x01, 0x00})
	out.Write(raw)
	out.Write([]byte{0x00, 0x01, 0x02, 0x03})
	return out.Bytes()
}

func generateTestSigningIdentity(t *testing.T, notBefore, notAfter time.Time) (pemBundle []byte, certDER []byte) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Apple Distribution: Test Team (TEAM123456)"},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	pemBundle = append(
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...,
	)
	return pemBundle, der
}

func makeMachOBytes(size int, fill byte) []byte {
	if size < 16 {
		size = 16
	}
	b := make([]byte, size)
	binary.LittleEndian.PutUint32(b[0:4], 0xfeedfacf) // MH_MAGIC_64
	for i := 4; i < len(b); i++ {
		b[i] = fill ^ byte(i%251)
	}
	return b
}

func writeZipEntryForTest(tb testing.TB, zw *zip.Writer, name string, data []byte, mode os.FileMode, method uint16) {
	tb.Helper()
	hdr := &zip.FileHeader{
		Name:     name,
		Method:   method,
		Modified: time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC),
	}
	hdr.SetMode(mode)
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		tb.Fatalf("create zip header %s: %v", name, err)
	}
	if len(data) > 0 {
		if _, err := w.Write(data); err != nil {
			tb.Fatalf("write zip entry %s: %v", name, err)
		}
	}
}

func readZipMapForTest(tb testing.TB, zipPath string) map[string]*zip.File {
	tb.Helper()
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		tb.Fatalf("open zip %s: %v", zipPath, err)
	}
	tb.Cleanup(func() { _ = zr.Close() })
	m := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		m[f.Name] = f
	}
	return m
}

func readZipBytesForTest(tb testing.TB, f *zip.File) []byte {
	tb.Helper()
	rc, err := f.Open()
	if err != nil {
		tb.Fatalf("open zip member %s: %v", f.Name, err)
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		tb.Fatalf("read zip member %s: %v", f.Name, err)
	}
	return data
}

func readZipRawBytesForTest(tb testing.TB, f *zip.File) []byte {
	tb.Helper()
	r, err := f.OpenRaw()
	if err != nil {
		tb.Fatalf("open raw zip member %s: %v", f.Name, err)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		tb.Fatalf("read raw zip member %s: %v", f.Name, err)
	}
	return data
}

func TestRepackSignedIPACorrectness(t *testing.T) {
	tmp := t.TempDir()
	origIPA := filepath.Join(tmp, "orig.ipa")
	signedRoot := filepath.Join(tmp, "signed")

	// 1. Build an IPA containing regular files, Deflate & Store entries,
	//    executables (0755 & 0555), symlinks, nested PlugIns, entries outside
	//    Payload/App.app, and files/dirs that will be deleted during signing.
	origFile, err := os.Create(origIPA)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(origFile)
	writeZipEntryForTest(t, zw, "Payload/", nil, os.ModeDir|0o755, zip.Store)
	writeZipEntryForTest(t, zw, "Payload/App.app/", nil, os.ModeDir|0o755, zip.Store)
	writeZipEntryForTest(t, zw, "Payload/App.app/Info.plist", buildTestInfoPlist("com.example.demo", "App"), 0o644, zip.Deflate)
	writeZipEntryForTest(t, zw, "Payload/App.app/App", makeMachOBytes(4096, 0x11), 0o755, zip.Deflate)
	writeZipEntryForTest(t, zw, "Payload/App.app/embedded.mobileprovision", []byte("old-main-profile"), 0o644, zip.Deflate)
	writeZipEntryForTest(t, zw, "Payload/App.app/Assets.car", bytes.Repeat([]byte("asset-payload-0123456789"), 200), 0o644, zip.Deflate)
	writeZipEntryForTest(t, zw, "Payload/App.app/media.bin", []byte("stored-media-bytes"), 0o644, zip.Store)
	writeZipEntryForTest(t, zw, "Payload/App.app/obsolete.txt", []byte("remove-me"), 0o644, zip.Deflate)
	writeZipEntryForTest(t, zw, "Payload/App.app/obsolete_dir/", nil, os.ModeDir|0o755, zip.Store)
	writeZipEntryForTest(t, zw, "Payload/App.app/obsolete_dir/stale.txt", []byte("stale"), 0o644, zip.Deflate)
	writeZipEntryForTest(t, zw, "Payload/App.app/Frameworks/Foo.framework/Versions/A/Foo", makeMachOBytes(1024, 0x22), 0o555, zip.Deflate)
	writeZipEntryForTest(t, zw, "Payload/App.app/Frameworks/Foo.framework/Versions/Current", []byte("A"), os.ModeSymlink|0o777, zip.Store)
	writeZipEntryForTest(t, zw, "Payload/App.app/Frameworks/Foo.framework/Retarget", []byte("Versions/Old/Foo"), os.ModeSymlink|0o777, zip.Store)
	writeZipEntryForTest(t, zw, "Payload/App.app/Frameworks/Foo.framework/DropLink", []byte("Versions/A/Drop"), os.ModeSymlink|0o777, zip.Store)
	writeZipEntryForTest(t, zw, "Payload/App.app/PlugIns/Widget.appex/Info.plist", buildTestInfoPlist("com.example.demo.widget", "Widget"), 0o644, zip.Deflate)
	writeZipEntryForTest(t, zw, "Payload/App.app/PlugIns/Widget.appex/Widget", makeMachOBytes(2048, 0x33), 0o755, zip.Deflate)
	writeZipEntryForTest(t, zw, "Payload/App.app/PlugIns/Widget.appex/embedded.mobileprovision", []byte("old-ext-profile"), 0o644, zip.Deflate)
	writeZipEntryForTest(t, zw, "SwiftSupport/iphoneos/libswiftCore.dylib", []byte("swift-support-bytes"), 0o755, zip.Deflate)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := origFile.Close(); err != nil {
		t.Fatal(err)
	}

	// 2. Populate signedRoot mirroring the extracted archive + signing changes.
	extractForTest := func(zipPath, dstRoot string) {
		zr, err := zip.OpenReader(zipPath)
		if err != nil {
			t.Fatal(err)
		}
		defer zr.Close()
		for _, f := range zr.File {
			dst := filepath.Join(dstRoot, filepath.FromSlash(f.Name))
			if f.FileInfo().IsDir() {
				if err := os.MkdirAll(dst, 0o755); err != nil {
					t.Fatal(err)
				}
				continue
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				t.Fatal(err)
			}
			data := readZipBytesForTest(t, f)
			if f.Mode()&os.ModeSymlink != 0 {
				if err := os.Symlink(string(data), dst); err != nil {
					t.Fatal(err)
				}
				continue
			}
			mode := (f.Mode().Perm() & 0o777) | 0o600
			if err := os.WriteFile(dst, data, mode); err != nil {
				t.Fatal(err)
			}
		}
	}
	extractForTest(origIPA, signedRoot)

	// Simulate zsign modifications:
	// - Replace App executable and downgrade disk mode to 0644 (like zsign ReallocCodeSignSpace rename).
	newAppMachO := makeMachOBytes(4352, 0x99)
	appDiskPath := filepath.Join(signedRoot, "Payload/App.app/App")
	if err := os.Remove(appDiskPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(appDiskPath, newAppMachO, 0o644); err != nil {
		t.Fatal(err)
	}
	// - Update provisioning profiles for main app and PlugIn.
	if err := os.WriteFile(filepath.Join(signedRoot, "Payload/App.app/embedded.mobileprovision"), []byte("new-main-profile"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(signedRoot, "Payload/App.app/PlugIns/Widget.appex/embedded.mobileprovision"), []byte("new-ext-profile"), 0o644); err != nil {
		t.Fatal(err)
	}
	// - Add new _CodeSignature/CodeResources for main app and PlugIn.
	for _, rel := range []string{
		"Payload/App.app/_CodeSignature/CodeResources",
		"Payload/App.app/PlugIns/Widget.appex/_CodeSignature/CodeResources",
	} {
		p := filepath.Join(signedRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("<plist><dict><key>signed</key><true/></dict></plist>"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// - Retarget one symlink, add one symlink, delete one symlink.
	retargetPath := filepath.Join(signedRoot, "Payload/App.app/Frameworks/Foo.framework/Retarget")
	if err := os.Remove(retargetPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("Versions/A/Foo", retargetPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("Versions/Current/Foo", filepath.Join(signedRoot, "Payload/App.app/Frameworks/Foo.framework/AddedLink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(signedRoot, "Payload/App.app/Frameworks/Foo.framework/DropLink")); err != nil {
		t.Fatal(err)
	}
	// - Delete obsolete file and directory.
	if err := os.Remove(filepath.Join(signedRoot, "Payload/App.app/obsolete.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(signedRoot, "Payload/App.app/obsolete_dir")); err != nil {
		t.Fatal(err)
	}

	origMap := readZipMapForTest(t, origIPA)

	for _, tc := range []struct {
		name        string
		modifiedSet map[string]bool
	}{
		{
			name: "explicit_modified_set",
			modifiedSet: map[string]bool{
				"Payload/App.app/App":                                           true,
				"Payload/App.app/embedded.mobileprovision":                      true,
				"Payload/App.app/PlugIns/Widget.appex/embedded.mobileprovision": true,
				"Payload/App.app/Frameworks/Foo.framework/Retarget":             true,
			},
		},
		{
			name:        "auto_detect_nil_modified_set",
			modifiedSet: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outIPA := filepath.Join(tmp, tc.name+".ipa")
			gotSHA, gotSize, err := repackSignedIPA(origIPA, signedRoot, outIPA, tc.modifiedSet)
			if err != nil {
				t.Fatalf("repackSignedIPA: %v", err)
			}

			// Streaming SHA-256 and size must match independent disk hash bit-for-bit.
			diskSHA, diskSize, err := hashReleaseFile(outIPA)
			if err != nil {
				t.Fatalf("hashReleaseFile: %v", err)
			}
			if gotSHA != diskSHA || gotSize != diskSize {
				t.Fatalf("hash/size mismatch: got (%s, %d), want (%s, %d)", gotSHA, gotSize, diskSHA, diskSize)
			}

			outMap := readZipMapForTest(t, outIPA)

			// Verify unmodified entries were raw-copied byte-for-byte.
			for _, name := range []string{
				"Payload/App.app/Assets.car",
				"Payload/App.app/media.bin",
				"Payload/App.app/Frameworks/Foo.framework/Versions/A/Foo",
				"Payload/App.app/Frameworks/Foo.framework/Versions/Current",
				"SwiftSupport/iphoneos/libswiftCore.dylib",
			} {
				of, nf := origMap[name], outMap[name]
				if nf == nil {
					t.Fatalf("missing unmodified entry %s", name)
				}
				if nf.Method != of.Method || nf.CRC32 != of.CRC32 || nf.CompressedSize64 != of.CompressedSize64 || nf.Mode() != of.Mode() {
					t.Fatalf("entry %s metadata changed: got (m=%d crc=%x csz=%d mode=%v), want (m=%d crc=%x csz=%d mode=%v)",
						name, nf.Method, nf.CRC32, nf.CompressedSize64, nf.Mode(), of.Method, of.CRC32, of.CompressedSize64, of.Mode())
				}
				if !bytes.Equal(readZipRawBytesForTest(t, nf), readZipRawBytesForTest(t, of)) {
					t.Fatalf("entry %s raw compressed bytes were not copied verbatim", name)
				}
			}

			// Verify modified executable kept 0755 permissions even though disk file was 0644.
			appEntry := outMap["Payload/App.app/App"]
			if appEntry == nil {
				t.Fatal("missing Payload/App.app/App")
			}
			if appEntry.Mode().Perm() != 0o755 {
				t.Fatalf("App executable mode = %o, want 0755", appEntry.Mode().Perm())
			}
			if !bytes.Equal(readZipBytesForTest(t, appEntry), newAppMachO) {
				t.Fatal("App executable content did not update")
			}

			// Verify updated provisioning profiles.
			if got := string(readZipBytesForTest(t, outMap["Payload/App.app/embedded.mobileprovision"])); got != "new-main-profile" {
				t.Fatalf("main profile = %q, want new-main-profile", got)
			}
			if got := string(readZipBytesForTest(t, outMap["Payload/App.app/PlugIns/Widget.appex/embedded.mobileprovision"])); got != "new-ext-profile" {
				t.Fatalf("ext profile = %q, want new-ext-profile", got)
			}

			// Verify newly added _CodeSignature directories and CodeResources files.
			for _, name := range []string{
				"Payload/App.app/_CodeSignature/",
				"Payload/App.app/_CodeSignature/CodeResources",
				"Payload/App.app/PlugIns/Widget.appex/_CodeSignature/",
				"Payload/App.app/PlugIns/Widget.appex/_CodeSignature/CodeResources",
			} {
				if outMap[name] == nil {
					t.Fatalf("missing added entry %s", name)
				}
			}

			// Verify symlinks (unmodified, modified, added).
			for name, wantTarget := range map[string]string{
				"Payload/App.app/Frameworks/Foo.framework/Versions/Current": "A",
				"Payload/App.app/Frameworks/Foo.framework/Retarget":         "Versions/A/Foo",
				"Payload/App.app/Frameworks/Foo.framework/AddedLink":        "Versions/Current/Foo",
			} {
				f := outMap[name]
				if f == nil {
					t.Fatalf("missing symlink %s", name)
				}
				if f.Mode()&os.ModeSymlink == 0 {
					t.Fatalf("entry %s mode = %v, want symlink bit set", name, f.Mode())
				}
				if f.Method != zip.Store {
					t.Fatalf("symlink %s method = %d, want Store", name, f.Method)
				}
				if got := string(readZipBytesForTest(t, f)); got != wantTarget {
					t.Fatalf("symlink %s target = %q, want %q", name, got, wantTarget)
				}
			}

			// Verify deleted files, directories, and symlinks are gone.
			for _, gone := range []string{
				"Payload/App.app/obsolete.txt",
				"Payload/App.app/obsolete_dir/",
				"Payload/App.app/obsolete_dir/stale.txt",
				"Payload/App.app/Frameworks/Foo.framework/DropLink",
			} {
				if outMap[gone] != nil {
					t.Fatalf("deleted entry %s should not exist in repacked IPA", gone)
				}
			}

			// Validate archive integrity with system unzip -t when installed.
			if unzipBin, err := exec.LookPath("unzip"); err == nil {
				cmd := exec.Command(unzipBin, "-tqq", outIPA)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("unzip -t failed on repacked IPA: %v\n%s", err, out)
				}
			}
		})
	}
}

func TestResignIOSReleaseEndToEndWithMockZSign(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell mock scripts require POSIX environment")
	}
	realOpenSSL, err := exec.LookPath("openssl")
	if err != nil {
		t.Skip("openssl binary not available")
	}
	resetIOSIdentityCache()
	t.Cleanup(resetIOSIdentityCache)

	db := openEventsTestDB(t)
	cfg := config.Default()
	cfg.Server.SecretKey = []byte("0123456789abcdef0123456789abcdef")

	tmp := t.TempDir()
	signingRoot := filepath.Join(tmp, "signing")
	binDir := filepath.Join(tmp, "bin")
	uploadDir := filepath.Join(tmp, "uploads")
	for _, d := range []string{signingRoot, binDir, uploadDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg.Server.SigningDir = signingRoot

	// Generate real signing key+cert and export encrypted distribution.p12 with real openssl.
	pemBundle, certDER := generateTestSigningIdentity(t, time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour))
	variantID := "var_fast_ios"
	variantSignDir := filepath.Join(signingRoot, variantID)
	profilesDir := filepath.Join(variantSignDir, "profiles")
	if err := os.MkdirAll(profilesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	policyJSON := `{"platform":"ios","identifier":"com.example.fast"}`
	if err := os.WriteFile(filepath.Join(variantSignDir, "policy.json"), []byte(policyJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	pemPath := filepath.Join(tmp, "id.pem")
	if err := os.WriteFile(pemPath, pemBundle, 0o600); err != nil {
		t.Fatal(err)
	}
	const p12Pass = "test-pass-123"
	if err := os.WriteFile(filepath.Join(variantSignDir, "password"), []byte(p12Pass), 0o600); err != nil {
		t.Fatal(err)
	}
	p12Path := filepath.Join(variantSignDir, "distribution.p12")
	if out, err := exec.Command(realOpenSSL, "pkcs12", "-export", "-in", pemPath, "-passout", "pass:"+p12Pass, "-out", p12Path).CombinedOutput(); err != nil {
		t.Fatalf("create test p12: %v\n%s", err, out)
	}

	// Build old & new Ad Hoc provisioning profiles for main app + extension.
	exp := time.Now().Add(24 * time.Hour)
	oldMainProf := buildTestMobileProvision(t, "com.example.fast", certDER, []string{"00008110-OLD00001"}, exp)
	oldExtProf := buildTestMobileProvision(t, "com.example.fast.widget", certDER, []string{"00008110-OLD00001"}, exp)
	newMainProf := buildTestMobileProvision(t, "com.example.fast", certDER, []string{"00008110-OLD00001", "00008110-NEW00002"}, exp)
	newExtProf := buildTestMobileProvision(t, "com.example.fast.widget", certDER, []string{"00008110-OLD00001", "00008110-NEW00002"}, exp)
	if err := os.WriteFile(filepath.Join(profilesDir, "com.example.fast.mobileprovision"), newMainProf, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profilesDir, "com.example.fast.widget.mobileprovision"), newExtProf, 0o600); err != nil {
		t.Fatal(err)
	}

	// Build realistic input IPA with main app, nested PlugIn, Mach-O framework,
	// read-only 0555 Mach-O binary, untouched assets, and SwiftSupport.
	ipaPath := filepath.Join(uploadDir, "app.ipa")
	origInPlaceMachO := makeMachOBytes(8192, 0x44)
	{
		f, err := os.Create(ipaPath)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(f)
		writeZipEntryForTest(t, zw, "Payload/", nil, os.ModeDir|0o755, zip.Store)
		writeZipEntryForTest(t, zw, "Payload/App.app/", nil, os.ModeDir|0o755, zip.Store)
		writeZipEntryForTest(t, zw, "Payload/App.app/Info.plist", buildTestInfoPlist("com.example.fast", "App"), 0o644, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/App", makeMachOBytes(16384, 0x10), 0o755, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/embedded.mobileprovision", oldMainProf, 0o644, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/Assets.car", bytes.Repeat([]byte("unmodified-asset-data"), 1024), 0o644, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/Frameworks/Lib.framework/Lib", origInPlaceMachO, 0o555, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/PlugIns/Widget.appex/Info.plist", buildTestInfoPlist("com.example.fast.widget", "Widget"), 0o644, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/PlugIns/Widget.appex/Widget", makeMachOBytes(4096, 0x20), 0o755, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/PlugIns/Widget.appex/embedded.mobileprovision", oldExtProf, 0o644, zip.Deflate)
		writeZipEntryForTest(t, zw, "SwiftSupport/iphoneos/libswiftCore.dylib", []byte("swift-runtime"), 0o755, zip.Deflate)
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	origSHA, origSize, err := hashReleaseFile(ipaPath)
	if err != nil {
		t.Fatal(err)
	}
	origAssetRaw := readZipRawBytesForTest(t, readZipMapForTest(t, ipaPath)["Payload/App.app/Assets.car"])

	// Seed DB records.
	prod := store.Product{ID: "prd_fast", Slug: "fast", Name: "FastApp", Published: true}
	variant := store.Variant{ID: variantID, ProductID: prod.ID, Platform: "ios", Identifier: "com.example.fast", Published: true}
	rel := store.Release{
		ID:          "rel_fast_1",
		VariantID:   variantID,
		Version:     "1.0.0",
		Build:       1,
		FileName:    "app.ipa",
		FileExt:     ".ipa",
		StoragePath: filepath.ToSlash(ipaPath),
		SHA256:      origSHA,
		SizeBytes:   origSize,
	}
	oldDBProf := parseProvisioningProfileToStore(rel.ID, oldMainProf)
	for _, rec := range []any{&prod, &variant, &rel, oldDBProf} {
		if err := db.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
	}

	// Create counting wrapper for openssl and directory-mode mock zsign.
	opensslLog := filepath.Join(tmp, "openssl.log")
	zsignLog := filepath.Join(tmp, "zsign.log")
	opensslScript := fmt.Sprintf("#!/bin/sh\necho \"$@\" >> %q\nexec %q \"$@\"\n", opensslLog, realOpenSSL)
	if err := os.WriteFile(filepath.Join(binDir, "openssl"), []byte(opensslScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// Mock zsign:
	// - Fails if -o is passed (proving directory mode is used!)
	// - Verifies -f and multiple -m flags
	// - Writes embedded.mobileprovision into main app and Widget.appex
	// - Creates _CodeSignature/CodeResources for both bundles
	// - Rewrites main App binary and chmods it 0644 (testing 0755 restoration)
	// - Mutates Frameworks/Lib.framework/Lib IN-PLACE with IDENTICAL size and
	//   IDENTICAL mtime (touch -r), simulating Linux overlayfs mmap writes!
	zsignScript := fmt.Sprintf(`#!/bin/sh
set -eu
echo "$@" >> %q
provs=""
force=0
while [ $# -gt 0 ]; do
  case "$1" in
    -o) echo "unexpected -o flag in directory fast-path" >&2; exit 2 ;;
    -f) force=1; shift ;;
    -k|-t) shift 2 ;;
    -m) provs="$provs
$2"; shift 2 ;;
    *) target="$1"; shift ;;
  esac
done
[ "$force" -eq 1 ] || { echo "missing -f flag" >&2; exit 3; }
[ -d "$target" ] || { echo "target is not a directory: $target" >&2; exit 4; }
main_prov=$(printf '%%s\n' "$provs" | sed -n '2p')
ext_prov=$(printf '%%s\n' "$provs" | sed -n '3p')
cp "$main_prov" "$target/embedded.mobileprovision"
cp "$ext_prov" "$target/PlugIns/Widget.appex/embedded.mobileprovision"
mkdir -p "$target/_CodeSignature" "$target/PlugIns/Widget.appex/_CodeSignature"
printf 'signed-main-code-resources' > "$target/_CodeSignature/CodeResources"
printf 'signed-ext-code-resources' > "$target/PlugIns/Widget.appex/_CodeSignature/CodeResources"
# Simulate ReallocCodeSignSpace replacing executable with 0644 file
rm -f "$target/App"
printf '\317\372\355\376signed-main-macho-payload' > "$target/App"
chmod 0644 "$target/App"
# Simulate in-place mmap signature update on Lib with SAME size AND SAME mtime
lib="$target/Frameworks/Lib.framework/Lib"
ref="$target/../lib_ref_mtime"
touch -r "$lib" "$ref"
printf 'ZSIGN' | dd of="$lib" bs=1 seek=64 conv=notrunc 2>/dev/null
touch -r "$ref" "$lib"
rm -f "$ref"
`, zsignLog)
	if err := os.WriteFile(filepath.Join(binDir, "zsign"), []byte(zsignScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// 1st re-sign: populates identity cache, signs via fast-path.
	if err := resignIOSRelease(context.Background(), db, cfg, rel); err != nil {
		t.Fatalf("1st resignIOSRelease failed: %v", err)
	}

	var updated store.Release
	if err := db.First(&updated, "id = ?", rel.ID).Error; err != nil {
		t.Fatal(err)
	}
	diskSHA, diskSize, err := hashReleaseFile(ipaPath)
	if err != nil {
		t.Fatal(err)
	}
	if updated.SHA256 != diskSHA || updated.SizeBytes != diskSize {
		t.Fatalf("DB hash/size = (%s, %d), want (%s, %d)", updated.SHA256, updated.SizeBytes, diskSHA, diskSize)
	}
	if updated.SHA256 == origSHA {
		t.Fatal("SHA256 did not change after re-signing")
	}

	// Verify DB ProvisioningProfile contains the newly registered UDID.
	var dbProf store.ProvisioningProfile
	if err := db.First(&dbProf, "release_id = ?", rel.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !listsUDIDs(dbProf.ProvisionedDevices, []string{"00008110-OLD00001", "00008110-NEW00002"}) {
		t.Fatalf("DB profile missing new UDID: %s", dbProf.ProvisionedDevices)
	}

	// Verify repacked IPA contents, raw-copied unmodified asset, permissions,
	// CodeResources, profiles, and same-size/same-mtime mmap-modified Mach-O.
	outMap := readZipMapForTest(t, ipaPath)
	if !bytes.Equal(readZipRawBytesForTest(t, outMap["Payload/App.app/Assets.car"]), origAssetRaw) {
		t.Fatal("unmodified Assets.car raw compressed bytes were not preserved verbatim")
	}
	if !bytes.Equal(readZipBytesForTest(t, outMap["Payload/App.app/embedded.mobileprovision"]), newMainProf) {
		t.Fatal("main embedded.mobileprovision mismatch")
	}
	if !bytes.Equal(readZipBytesForTest(t, outMap["Payload/App.app/PlugIns/Widget.appex/embedded.mobileprovision"]), newExtProf) {
		t.Fatal("extension embedded.mobileprovision mismatch")
	}
	if got := string(readZipBytesForTest(t, outMap["Payload/App.app/_CodeSignature/CodeResources"])); got != "signed-main-code-resources" {
		t.Fatalf("main CodeResources = %q", got)
	}
	if got := string(readZipBytesForTest(t, outMap["Payload/App.app/PlugIns/Widget.appex/_CodeSignature/CodeResources"])); got != "signed-ext-code-resources" {
		t.Fatalf("ext CodeResources = %q", got)
	}
	if perm := outMap["Payload/App.app/App"].Mode().Perm(); perm != 0o755 {
		t.Fatalf("App executable perm = %o, want 0755", perm)
	}
	libEntry := outMap["Payload/App.app/Frameworks/Lib.framework/Lib"]
	libBytes := readZipBytesForTest(t, libEntry)
	if len(libBytes) != len(origInPlaceMachO) || string(libBytes[64:69]) != "ZSIGN" {
		t.Fatalf("same-size/same-mtime mmap Mach-O edit was NOT detected! got len=%d slice=%q", len(libBytes), string(libBytes[64:69]))
	}
	if libEntry.Mode().Perm() != 0o555 {
		t.Fatalf("Lib Mach-O perm = %o, want 0555", libEntry.Mode().Perm())
	}

	// Verify zero leftover temp files/dirs in uploadDir.
	entries, err := os.ReadDir(uploadDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "app.ipa" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("leftover temp files in uploadDir: %v", names)
	}

	// Verify openssl ran on 1st call, then check 2nd re-sign hits identity cache (0 openssl calls!).
	opensslLines1 := countNonEmptyLines(t, opensslLog)
	if opensslLines1 != 2 {
		t.Fatalf("expected 2 openssl invocations on cold identity cache, got %d", opensslLines1)
	}

	// Update profiles for a 3rd device and run 2nd re-sign with same .p12 identity.
	thirdMainProf := buildTestMobileProvision(t, "com.example.fast", certDER, []string{"00008110-OLD00001", "00008110-NEW00002", "00008110-THIRD03"}, exp)
	thirdExtProf := buildTestMobileProvision(t, "com.example.fast.widget", certDER, []string{"00008110-OLD00001", "00008110-NEW00002", "00008110-THIRD03"}, exp)
	if err := os.WriteFile(filepath.Join(profilesDir, "com.example.fast.mobileprovision"), thirdMainProf, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profilesDir, "com.example.fast.widget.mobileprovision"), thirdExtProf, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := resignIOSRelease(context.Background(), db, cfg, updated); err != nil {
		t.Fatalf("2nd resignIOSRelease failed: %v", err)
	}
	opensslLines2 := countNonEmptyLines(t, opensslLog)
	if opensslLines2 != opensslLines1 {
		t.Fatalf("expected 0 additional openssl invocations on cached identity, got %d -> %d", opensslLines1, opensslLines2)
	}
	var dbProf2 store.ProvisioningProfile
	if err := db.First(&dbProf2, "release_id = ?", rel.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !listsUDIDs(dbProf2.ProvisionedDevices, []string{"00008110-THIRD03"}) {
		t.Fatalf("DB profile missing 3rd UDID after 2nd resign: %s", dbProf2.ProvisionedDevices)
	}
}

func countNonEmptyLines(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	n := 0
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

func TestSignIOSReleaseFallbackWhenZSignRequiresOutputFlag(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell mock scripts require POSIX environment")
	}
	realOpenSSL, err := exec.LookPath("openssl")
	if err != nil {
		t.Skip("openssl binary not available")
	}
	resetIOSIdentityCache()
	t.Cleanup(resetIOSIdentityCache)

	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	signDir := filepath.Join(tmp, "materials")
	profilesDir := filepath.Join(signDir, "profiles")
	for _, d := range []string{binDir, profilesDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	pemBundle, certDER := generateTestSigningIdentity(t, time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour))
	if err := os.WriteFile(filepath.Join(tmp, "id.pem"), pemBundle, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(signDir, "password"), []byte("pw"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(realOpenSSL, "pkcs12", "-export", "-in", filepath.Join(tmp, "id.pem"), "-passout", "pass:pw", "-out", filepath.Join(signDir, "distribution.p12")).CombinedOutput(); err != nil {
		t.Fatalf("create p12: %v\n%s", err, out)
	}

	exp := time.Now().Add(24 * time.Hour)
	oldProf := buildTestMobileProvision(t, "com.example.fallback", certDER, []string{"00008110-OLD"}, exp)
	newProf := buildTestMobileProvision(t, "com.example.fallback", certDER, []string{"00008110-OLD", "00008110-NEW"}, exp)
	if err := os.WriteFile(filepath.Join(profilesDir, "com.example.fallback.mobileprovision"), newProf, 0o600); err != nil {
		t.Fatal(err)
	}

	inputIPA := filepath.Join(tmp, "in.ipa")
	{
		f, err := os.Create(inputIPA)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(f)
		writeZipEntryForTest(t, zw, "Payload/App.app/Info.plist", buildTestInfoPlist("com.example.fallback", "App"), 0o644, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/App", makeMachOBytes(512, 0x55), 0o755, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/embedded.mobileprovision", oldProf, 0o644, zip.Deflate)
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
	}

	// Pre-build a valid fallback output IPA that the legacy mock zsign copies when -o is passed.
	prebuiltOut := filepath.Join(tmp, "prebuilt.ipa")
	{
		f, err := os.Create(prebuiltOut)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(f)
		writeZipEntryForTest(t, zw, "Payload/App.app/Info.plist", buildTestInfoPlist("com.example.fallback", "App"), 0o644, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/App", makeMachOBytes(512, 0x66), 0o755, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/embedded.mobileprovision", newProf, 0o644, zip.Deflate)
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
	}

	zsignScript := fmt.Sprintf(`#!/bin/sh
set -eu
out=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -k|-t|-z|-m) shift 2 ;;
    -f) shift ;;
    *) shift ;;
  esac
done
if [ -z "$out" ]; then
  echo ">>> Use -o option to specify the output file." >&2
  exit 1
fi
cp %q "$out"
`, prebuiltOut)
	if err := os.WriteFile(filepath.Join(binDir, "zsign"), []byte(zsignScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	outputIPA := filepath.Join(tmp, "out.ipa")
	res, err := signPackageTo(context.Background(), "ios", inputIPA, outputIPA, releaseSigningPolicy{Platform: "ios", Identifier: "com.example.fallback"}, signDir, nil, nil)
	if err != nil {
		t.Fatalf("fallback signPackageTo failed: %v", err)
	}
	if !res.Replaced {
		t.Fatal("expected Replaced=true")
	}
	gotProf := readZipBytesForTest(t, readZipMapForTest(t, outputIPA)["Payload/App.app/embedded.mobileprovision"])
	if !bytes.Equal(gotProf, newProf) {
		t.Fatal("fallback output did not contain expected profile")
	}
}

func TestSignIOSReleaseRejectsSymlinkInUploadedIPA(t *testing.T) {
	ipa := filepath.Join(t.TempDir(), "symlink.ipa")
	f, err := os.Create(ipa)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	writeZipEntryForTest(t, zw, "Payload/App.app/Info.plist", buildTestInfoPlist("com.example.sym", "App"), 0o644, zip.Deflate)
	writeZipEntryForTest(t, zw, "Payload/App.app/App", makeMachOBytes(128, 1), 0o755, zip.Deflate)
	writeZipEntryForTest(t, zw, "Payload/App.app/link", []byte("../../etc/passwd"), os.ModeSymlink|0o777, zip.Store)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	if _, _, err := readIPABundles(ipa, "com.example.sym"); err == nil || !strings.Contains(err.Error(), "unsupported archive entry") {
		t.Fatalf("expected symlink rejection, got err=%v", err)
	}
}

func TestSignIOSReleaseHarshErrorsAndCleanup(t *testing.T) {
	assertNoTempLeftovers := func(t *testing.T, dir string, allowed map[string]bool) {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("readdir %s: %v", dir, err)
		}
		for _, e := range entries {
			if !allowed[e.Name()] {
				t.Fatalf("unexpected leftover temp file/dir %q in %s", e.Name(), dir)
			}
		}
	}

	t.Run("corrupt_and_truncated_ipa", func(t *testing.T) {
		dir := t.TempDir()
		corruptIPA := filepath.Join(dir, "corrupt.ipa")
		if err := os.WriteFile(corruptIPA, []byte("PK\x03\x04not-a-valid-zip"), 0o600); err != nil {
			t.Fatal(err)
		}
		outIPA := filepath.Join(dir, "out.ipa")
		if _, _, err := repackSignedIPA(corruptIPA, dir, outIPA, nil); err == nil {
			t.Fatal("expected error for corrupt IPA")
		}
		if _, err := os.Stat(outIPA); !os.IsNotExist(err) {
			t.Fatal("partial outIPA should not exist after error")
		}
		if _, err := signPackageTo(context.Background(), "ios", corruptIPA, outIPA, releaseSigningPolicy{Platform: "ios", Identifier: "com.example.a"}, dir, nil, nil); err == nil {
			t.Fatal("expected error from signPackageTo on corrupt IPA")
		}
		assertNoTempLeftovers(t, dir, map[string]bool{"corrupt.ipa": true})
	})

	t.Run("corrupt_deflate_payload_during_extraction", func(t *testing.T) {
		dir := t.TempDir()
		badIPA := filepath.Join(dir, "bad_deflate.ipa")
		f, err := os.Create(badIPA)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(f)
		writeZipEntryForTest(t, zw, "Payload/App.app/Info.plist", buildTestInfoPlist("com.example.bad", "App"), 0o644, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/App", makeMachOBytes(256, 7), 0o755, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/data.bin", bytes.Repeat([]byte("compressible-data-block-"), 200), 0o644, zip.Deflate)
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()

		// Corrupt the compressed payload bytes of data.bin without breaking the central directory.
		raw, err := os.ReadFile(badIPA)
		if err != nil {
			t.Fatal(err)
		}
		zr, err := zip.OpenReader(badIPA)
		if err != nil {
			t.Fatal(err)
		}
		var off int64
		var csize uint64
		for _, entry := range zr.File {
			if entry.Name == "Payload/App.app/data.bin" {
				off, err = entry.DataOffset()
				if err != nil {
					t.Fatal(err)
				}
				csize = entry.CompressedSize64
			}
		}
		_ = zr.Close()
		for i := int64(0); i < int64(csize) && off+i < int64(len(raw)); i++ {
			raw[off+i] ^= 0xff
		}
		if err := os.WriteFile(badIPA, raw, 0o600); err != nil {
			t.Fatal(err)
		}

		zr2, err := zip.OpenReader(badIPA)
		if err != nil {
			t.Fatal(err)
		}
		defer zr2.Close()
		extractDir := filepath.Join(dir, "ext")
		if _, _, err := extractAppBundleForSigning(context.Background(), &zr2.Reader, extractDir, "Payload/App.app", map[string]bool{"Payload/App.app/App": true}, time.Now().Add(-time.Hour)); err == nil {
			t.Fatal("expected error extracting corrupt deflate entry")
		}
	})

	t.Run("disk_write_error_cleans_up", func(t *testing.T) {
		dir := t.TempDir()
		origIPA := filepath.Join(dir, "ok.ipa")
		signedRoot := filepath.Join(dir, "signed")
		f, err := os.Create(origIPA)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(f)
		writeZipEntryForTest(t, zw, "Payload/App.app/Info.plist", buildTestInfoPlist("com.example.disk", "App"), 0o644, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/App", makeMachOBytes(128, 3), 0o755, zip.Deflate)
		_ = zw.Close()
		_ = f.Close()
		if err := os.MkdirAll(filepath.Join(signedRoot, "Payload/App.app"), 0o755); err != nil {
			t.Fatal(err)
		}
		badOut := filepath.Join(dir, "does-not-exist", "out.ipa")
		if _, _, err := repackSignedIPA(origIPA, signedRoot, badOut, map[string]bool{}); err == nil {
			t.Fatal("expected error writing to non-existent directory")
		}
		assertNoTempLeftovers(t, dir, map[string]bool{"ok.ipa": true, "signed": true})
	})

	t.Run("context_cancellation_cleanup", func(t *testing.T) {
		dir := t.TempDir()
		origIPA := filepath.Join(dir, "ok.ipa")
		signedRoot := filepath.Join(dir, "signed")
		f, err := os.Create(origIPA)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(f)
		writeZipEntryForTest(t, zw, "Payload/App.app/Info.plist", buildTestInfoPlist("com.example.cancel", "App"), 0o644, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/App", makeMachOBytes(128, 3), 0o755, zip.Deflate)
		_ = zw.Close()
		_ = f.Close()
		if err := os.MkdirAll(filepath.Join(signedRoot, "Payload/App.app"), 0o755); err != nil {
			t.Fatal(err)
		}
		zr, err := zip.OpenReader(origIPA)
		if err != nil {
			t.Fatal(err)
		}
		defer zr.Close()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		outIPA := filepath.Join(dir, "canceled.ipa")
		if _, _, err := repackSignedIPAReader(ctx, &zr.Reader, signedRoot, outIPA, "", map[string]bool{}); err == nil {
			t.Fatal("expected context cancellation error")
		}
		if _, err := os.Stat(outIPA); !os.IsNotExist(err) {
			t.Fatal("canceled repack must not leave partial output file")
		}
		assertNoTempLeftovers(t, dir, map[string]bool{"ok.ipa": true, "signed": true})
	})

	t.Run("context_cancellation_mid_zsign_cleans_up", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("shell mock scripts require POSIX environment")
		}
		realOpenSSL, err := exec.LookPath("openssl")
		if err != nil {
			t.Skip("openssl binary not available")
		}
		resetIOSIdentityCache()
		t.Cleanup(resetIOSIdentityCache)

		dir := t.TempDir()
		binDir := filepath.Join(dir, "bin")
		signDir := filepath.Join(dir, "sign")
		profilesDir := filepath.Join(signDir, "profiles")
		uploadDir := filepath.Join(dir, "uploads")
		for _, d := range []string{binDir, profilesDir, uploadDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		pemBundle, certDER := generateTestSigningIdentity(t, time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour))
		if err := os.WriteFile(filepath.Join(dir, "id.pem"), pemBundle, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(signDir, "password"), []byte("pw"), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(realOpenSSL, "pkcs12", "-export", "-in", filepath.Join(dir, "id.pem"), "-passout", "pass:pw", "-out", filepath.Join(signDir, "distribution.p12")).CombinedOutput(); err != nil {
			t.Fatalf("create p12: %v\n%s", err, out)
		}
		exp := time.Now().Add(24 * time.Hour)
		prof := buildTestMobileProvision(t, "com.example.slow", certDER, []string{"00008110-OLD"}, exp)
		if err := os.WriteFile(filepath.Join(profilesDir, "com.example.slow.mobileprovision"), prof, 0o600); err != nil {
			t.Fatal(err)
		}

		ipaPath := filepath.Join(uploadDir, "slow.ipa")
		f, err := os.Create(ipaPath)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(f)
		writeZipEntryForTest(t, zw, "Payload/App.app/Info.plist", buildTestInfoPlist("com.example.slow", "App"), 0o644, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/App", makeMachOBytes(512, 9), 0o755, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/embedded.mobileprovision", prof, 0o644, zip.Deflate)
		_ = zw.Close()
		_ = f.Close()

		marker := filepath.Join(dir, "zsign_started")
		slowZsign := fmt.Sprintf("#!/bin/sh\ntouch %q\nexec sleep 30\n", marker)
		if err := os.WriteFile(filepath.Join(binDir, "zsign"), []byte(slowZsign), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			for i := 0; i < 100; i++ {
				if _, err := os.Stat(marker); err == nil {
					cancel()
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
			cancel()
		}()

		outPath := filepath.Join(uploadDir, ".resign-slow.ipa")
		if _, err := signPackageTo(ctx, "ios", ipaPath, outPath, releaseSigningPolicy{Platform: "ios", Identifier: "com.example.slow"}, signDir, nil, nil); err == nil {
			t.Fatal("expected cancellation error")
		}
		assertNoTempLeftovers(t, uploadDir, map[string]bool{"slow.ipa": true})
	})

	t.Run("expired_cert_evicted_from_identity_cache", func(t *testing.T) {
		resetIOSIdentityCache()
		t.Cleanup(resetIOSIdentityCache)
		expiredPEM, _ := generateTestSigningIdentity(t, time.Now().Add(-48*time.Hour), time.Now().Add(-time.Hour))
		expiredCert := signingLeaf(expiredPEM)
		if expiredCert == nil {
			t.Fatal("expected expired leaf cert")
		}
		var key [32]byte
		key[0] = 0x42
		putCachedIOSIdentity(key, expiredCert, []byte("fake-p12"))
		if _, ok := getCachedIOSIdentity(key); ok {
			t.Fatal("expired certificate must not be returned from cache")
		}
		iosIdentityCache.Lock()
		_, stillPresent := iosIdentityCache.entries[key]
		iosIdentityCache.Unlock()
		if stillPresent {
			t.Fatal("expired certificate must be evicted from cache")
		}
	})
}

// buildSyntheticBenchmarkIPA creates a realistic ~80-95 MB mixed-entropy IPA
// with 2,000 entries:
//   - ~50 MB compressible code/Mach-O/JS/JSON assets (including main Mach-O and PlugIn)
//   - ~70 MB high-entropy media/asset payloads
//   - nested PlugIns/Widget.appex and framework symlinks
//
// It also writes a pre-extracted signedRoot with realistic post-zsign updates.
func buildSyntheticBenchmarkIPA(b *testing.B, dir string) (origIPA, signedRoot string, modifiedSet map[string]bool) {
	b.Helper()
	origIPA = filepath.Join(dir, "synthetic_100mb.ipa")
	signedRoot = filepath.Join(dir, "signed_root")

	rng := mathrand.New(mathrand.NewSource(42))
	// Pre-generate deterministic high-entropy block (incompressible media/PNG/Assets.car)
	// and compressible code/JS/Mach-O template block.
	const highEntropyBlockSize = 256 * 1024
	highEntropy := make([]byte, highEntropyBlockSize)
	_, _ = rng.Read(highEntropy)

	// Pre-generate realistic mixed-entropy compressible code/Mach-O/JS pool
	// (~2:1 compressibility like real ARM64 binaries, JSON, and minified JS,
	// avoiding trivially repeated strings that deflate skips in 1 step).
	const codePoolSize = 512 * 1024
	codePool := make([]byte, 0, codePoolSize)
	vocab := []string{
		"function ", "return ", "const ", "export ", "async ", "await ", "interface ",
		"class ", "constructor(", "this.state", "props.release", "bundleID", "version",
		"Object.assign", "Promise.all", "Array.from", "JSON.parse", "try{", "}catch(e){",
		"if(ctx.done)", "else if(", "switch(kind){", "case 'ios':", "break;",
		"\"identifier\":\"com.example.app\",", "\"sha256\":\"", "\"size_bytes\":",
		"\x00\x00\x00\x00", "\xff\x83\x00\xd1", "\xfd\x7b\xbf\xa9", "\xfd\x03\x00\x91", "\xc0\x03\x5f\xd6",
	}
	for len(codePool) < codePoolSize {
		tok := vocab[rng.Intn(len(vocab))]
		codePool = append(codePool, tok...)
		if rng.Intn(5) == 0 {
			codePool = append(codePool, fmt.Sprintf("v%d_%x;", rng.Intn(9999), rng.Uint32())...)
		}
	}
	codePool = codePool[:codePoolSize]

	f, err := os.Create(origIPA)
	if err != nil {
		b.Fatal(err)
	}
	zw := zip.NewWriter(f)
	// Use standard level 6 matching real Xcode/IPA archives.
	zw.RegisterCompressor(zip.Deflate, func(out io.Writer) (io.WriteCloser, error) {
		return flate.NewWriter(out, 6)
	})

	writeZipEntryForTest(b, zw, "Payload/", nil, os.ModeDir|0o755, zip.Store)
	writeZipEntryForTest(b, zw, "Payload/BenchmarkApp.app/", nil, os.ModeDir|0o755, zip.Store)
	writeZipEntryForTest(b, zw, "Payload/BenchmarkApp.app/Info.plist", buildTestInfoPlist("com.example.bench", "BenchmarkApp"), 0o644, zip.Deflate)
	// Main Mach-O (~2 MB realistic ~2:1 compressible executable) + extension Mach-O (256 KB)
	mainMachO := makeMachOBytes(2*1024*1024, 0x3a)
	for pos := 1024; pos < len(mainMachO); {
		n := copy(mainMachO[pos:], codePool)
		pos += n
	}
	writeZipEntryForTest(b, zw, "Payload/BenchmarkApp.app/BenchmarkApp", mainMachO, 0o755, zip.Deflate)
	writeZipEntryForTest(b, zw, "Payload/BenchmarkApp.app/embedded.mobileprovision", bytes.Repeat([]byte("old-provisioning-profile-"), 400), 0o644, zip.Deflate)
	writeZipEntryForTest(b, zw, "Payload/BenchmarkApp.app/_CodeSignature/CodeResources", bytes.Repeat([]byte("<key>f</key><data>AAAA</data>\n"), 2000), 0o644, zip.Deflate)

	// Nested PlugIn extension
	extMachO := makeMachOBytes(256*1024, 0x5b)
	writeZipEntryForTest(b, zw, "Payload/BenchmarkApp.app/PlugIns/Widget.appex/Info.plist", buildTestInfoPlist("com.example.bench.widget", "Widget"), 0o644, zip.Deflate)
	writeZipEntryForTest(b, zw, "Payload/BenchmarkApp.app/PlugIns/Widget.appex/Widget", extMachO, 0o755, zip.Deflate)
	writeZipEntryForTest(b, zw, "Payload/BenchmarkApp.app/PlugIns/Widget.appex/embedded.mobileprovision", bytes.Repeat([]byte("old-ext-profile-"), 300), 0o644, zip.Deflate)
	writeZipEntryForTest(b, zw, "Payload/BenchmarkApp.app/PlugIns/Widget.appex/_CodeSignature/CodeResources", bytes.Repeat([]byte("<key>w</key><data>BBBB</data>\n"), 200), 0o644, zip.Deflate)

	// Framework symlinks
	writeZipEntryForTest(b, zw, "Payload/BenchmarkApp.app/Frameworks/CoreKit.framework/Versions/A/CoreKit", makeMachOBytes(512*1024, 0x7c), 0o755, zip.Deflate)
	writeZipEntryForTest(b, zw, "Payload/BenchmarkApp.app/Frameworks/CoreKit.framework/Versions/Current", []byte("A"), os.ModeSymlink|0o777, zip.Store)
	writeZipEntryForTest(b, zw, "Payload/BenchmarkApp.app/Frameworks/CoreKit.framework/CoreKit", []byte("Versions/Current/CoreKit"), os.ModeSymlink|0o777, zip.Store)

	// ~48 MB realistic ~2.2:1 compressible code/Mach-O/JS/nib chunks across 800 entries (60 KB each)
	jsBuf := make([]byte, 60*1024)
	for i := 0; i < 800; i++ {
		off := (i * 599) % (len(codePool) - len(jsBuf))
		copy(jsBuf, codePool[off:off+len(jsBuf)])
		binary.LittleEndian.PutUint32(jsBuf[0:4], uint32(i))
		name := fmt.Sprintf("Payload/BenchmarkApp.app/bundles/chunk_%04d.js", i)
		writeZipEntryForTest(b, zw, name, jsBuf, 0o644, zip.Deflate)
	}

	// ~60 MB high-entropy media / PNG / Assets.car chunks across 1,189 entries (~52 KB each)
	mediaBuf := make([]byte, 52*1024)
	for i := 0; i < 1189; i++ {
		off := (i * 131) % (len(highEntropy) - len(mediaBuf))
		copy(mediaBuf, highEntropy[off:off+len(mediaBuf)])
		binary.LittleEndian.PutUint32(mediaBuf[0:4], uint32(i))
		name := fmt.Sprintf("Payload/BenchmarkApp.app/assets/media_%04d.bin", i)
		writeZipEntryForTest(b, zw, name, mediaBuf, 0o644, zip.Deflate)
	}

	if err := zw.Close(); err != nil {
		b.Fatal(err)
	}
	if err := f.Close(); err != nil {
		b.Fatal(err)
	}

	// Extract once into signedRoot (preserving symlinks) and apply realistic post-zsign mutations.
	zr, err := zip.OpenReader(origIPA)
	if err != nil {
		b.Fatal(err)
	}
	for _, entry := range zr.File {
		dst := filepath.Join(signedRoot, filepath.FromSlash(entry.Name))
		if entry.FileInfo().IsDir() {
			if err := os.MkdirAll(dst, 0o755); err != nil {
				b.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			b.Fatal(err)
		}
		data := readZipBytesForTest(b, entry)
		if entry.Mode()&os.ModeSymlink != 0 {
			if err := os.Symlink(string(data), dst); err != nil {
				b.Fatal(err)
			}
			continue
		}
		if err := os.WriteFile(dst, data, (entry.Mode().Perm()&0o777)|0o600); err != nil {
			b.Fatal(err)
		}
	}
	_ = zr.Close()

	// Modify only the files zsign modifies: profiles, CodeResources, and executable signatures.
	modifiedSet = map[string]bool{
		"Payload/BenchmarkApp.app/embedded.mobileprovision":                          true,
		"Payload/BenchmarkApp.app/_CodeSignature/CodeResources":                      true,
		"Payload/BenchmarkApp.app/PlugIns/Widget.appex/embedded.mobileprovision":     true,
		"Payload/BenchmarkApp.app/PlugIns/Widget.appex/_CodeSignature/CodeResources": true,
		"Payload/BenchmarkApp.app/PlugIns/Widget.appex/Widget":                       true,
	}
	if err := os.WriteFile(filepath.Join(signedRoot, "Payload/BenchmarkApp.app/embedded.mobileprovision"), bytes.Repeat([]byte("new-provisioning-profile-"), 420), 0o644); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(signedRoot, "Payload/BenchmarkApp.app/_CodeSignature/CodeResources"), bytes.Repeat([]byte("<key>f</key><data>CCCC</data>\n"), 2050), 0o644); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(signedRoot, "Payload/BenchmarkApp.app/PlugIns/Widget.appex/embedded.mobileprovision"), bytes.Repeat([]byte("new-ext-profile-"), 320), 0o644); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(signedRoot, "Payload/BenchmarkApp.app/PlugIns/Widget.appex/_CodeSignature/CodeResources"), bytes.Repeat([]byte("<key>w</key><data>DDDD</data>\n"), 210), 0o644); err != nil {
		b.Fatal(err)
	}
	copy(extMachO[len(extMachO)-64:], []byte("NEW-CMS-SIGNATURE-BLOCK"))
	if err := os.WriteFile(filepath.Join(signedRoot, "Payload/BenchmarkApp.app/PlugIns/Widget.appex/Widget"), extMachO, 0o755); err != nil {
		b.Fatal(err)
	}

	return origIPA, signedRoot, modifiedSet
}

func fullGoDeflate6Repack(signedRoot, outIPA string) (string, int64, error) {
	outFile, err := os.Create(outIPA)
	if err != nil {
		return "", 0, err
	}
	hasher := sha256.New()
	var counter writeCounter
	zw := zip.NewWriter(io.MultiWriter(outFile, hasher, &counter))
	zw.RegisterCompressor(zip.Deflate, func(out io.Writer) (io.WriteCloser, error) {
		return flate.NewWriter(out, 6)
	})
	buf := make([]byte, 64*1024)
	err = filepath.WalkDir(signedRoot, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || p == signedRoot {
			return walkErr
		}
		rel, err := filepath.Rel(signedRoot, p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return writeZipEntryFromDisk(zw, filepath.ToSlash(rel), p, info, nil, buf)
	})
	if err != nil {
		_ = zw.Close()
		_ = outFile.Close()
		return "", 0, err
	}
	if err := zw.Close(); err != nil {
		_ = outFile.Close()
		return "", 0, err
	}
	if err := outFile.Close(); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hasher.Sum(nil)), counter.n, nil
}

func BenchmarkIPARepackComparison(b *testing.B) {
	dir := b.TempDir()
	origIPA, signedRoot, modifiedSet := buildSyntheticBenchmarkIPA(b, dir)
	origInfo, err := os.Stat(origIPA)
	if err != nil {
		b.Fatal(err)
	}
	origMB := float64(origInfo.Size()) / (1024 * 1024)
	b.Logf("Synthetic IPA: %.2f MB (%d bytes), 2000 entries (50 MB compressible + 70 MB media + symlinks + PlugIns)", origMB, origInfo.Size())

	b.Run("Baseline_ExternalZip6", func(b *testing.B) {
		zipBin, err := exec.LookPath("zip")
		if err != nil {
			b.Skip("zip binary not available")
		}
		outIPA := filepath.Join(dir, "out_zip6.ipa")
		b.ReportAllocs()
		b.ResetTimer()
		var lastSize int64
		for i := 0; i < b.N; i++ {
			_ = os.Remove(outIPA)
			cmd := exec.Command(zipBin, "-q", "-r", "-y", "-6", outIPA, "Payload")
			cmd.Dir = signedRoot
			if out, err := cmd.CombinedOutput(); err != nil {
				b.Fatalf("zip -6 failed: %v\n%s", err, out)
			}
			_, sz, err := hashReleaseFile(outIPA)
			if err != nil {
				b.Fatal(err)
			}
			lastSize = sz
		}
		b.ReportMetric(float64(lastSize)/(1024*1024), "out_MB")
	})

	b.Run("Baseline_ExternalUnzipAndZip6", func(b *testing.B) {
		zipBin, err1 := exec.LookPath("zip")
		unzipBin, err2 := exec.LookPath("unzip")
		if err1 != nil || err2 != nil {
			b.Skip("zip/unzip binaries not available")
		}
		outIPA := filepath.Join(dir, "out_unzip_zip6.ipa")
		b.ReportAllocs()
		b.ResetTimer()
		var lastSize int64
		for i := 0; i < b.N; i++ {
			work := filepath.Join(dir, fmt.Sprintf("unzip_work_%d", i))
			_ = os.RemoveAll(work)
			_ = os.Remove(outIPA)
			if out, err := exec.Command(unzipBin, "-qq", origIPA, "-d", work).CombinedOutput(); err != nil {
				b.Fatalf("unzip failed: %v\n%s", err, out)
			}
			cmd := exec.Command(zipBin, "-q", "-r", "-y", "-6", outIPA, "Payload")
			cmd.Dir = work
			if out, err := cmd.CombinedOutput(); err != nil {
				b.Fatalf("zip -6 failed: %v\n%s", err, out)
			}
			_, sz, err := hashReleaseFile(outIPA)
			if err != nil {
				b.Fatal(err)
			}
			lastSize = sz
			_ = os.RemoveAll(work)
		}
		b.ReportMetric(float64(lastSize)/(1024*1024), "out_MB")
	})

	b.Run("Baseline_GoFullDeflate6", func(b *testing.B) {
		outIPA := filepath.Join(dir, "out_go_flate6.ipa")
		b.ReportAllocs()
		b.ResetTimer()
		var lastSize int64
		for i := 0; i < b.N; i++ {
			_, sz, err := fullGoDeflate6Repack(signedRoot, outIPA)
			if err != nil {
				b.Fatal(err)
			}
			lastSize = sz
		}
		b.ReportMetric(float64(lastSize)/(1024*1024), "out_MB")
	})

	b.Run("FastPath_RepackSignedIPA_RawCopy", func(b *testing.B) {
		outIPA := filepath.Join(dir, "out_fastpath.ipa")
		b.ReportAllocs()
		b.ResetTimer()
		var lastSize int64
		for i := 0; i < b.N; i++ {
			_, sz, err := repackSignedIPA(origIPA, signedRoot, outIPA, modifiedSet)
			if err != nil {
				b.Fatal(err)
			}
			lastSize = sz
		}
		b.ReportMetric(float64(lastSize)/(1024*1024), "out_MB")
	})

	b.Run("FastPath_RepackSignedIPA_With2MBMainMachOModified", func(b *testing.B) {
		modWithMain := make(map[string]bool, len(modifiedSet)+1)
		for k, v := range modifiedSet {
			modWithMain[k] = v
		}
		modWithMain["Payload/BenchmarkApp.app/BenchmarkApp"] = true
		outIPA := filepath.Join(dir, "out_fastpath_macho.ipa")
		b.ReportAllocs()
		b.ResetTimer()
		var lastSize int64
		for i := 0; i < b.N; i++ {
			_, sz, err := repackSignedIPA(origIPA, signedRoot, outIPA, modWithMain)
			if err != nil {
				b.Fatal(err)
			}
			lastSize = sz
		}
		b.ReportMetric(float64(lastSize)/(1024*1024), "out_MB")
	})

	b.Run("FastPath_ParallelExtractAndRepack_FullIO", func(b *testing.B) {
		outIPA := filepath.Join(dir, "out_full_fastpath.ipa")
		// Build a symlink-free copy matching uploaded IPA security rules for full extract+repack.
		noSymIPA := filepath.Join(dir, "nosym.ipa")
		{
			zr, err := zip.OpenReader(origIPA)
			if err != nil {
				b.Fatal(err)
			}
			nf, err := os.Create(noSymIPA)
			if err != nil {
				b.Fatal(err)
			}
			nzw := zip.NewWriter(nf)
			cpBuf := make([]byte, 256*1024)
			for _, f := range zr.File {
				if f.Mode()&os.ModeSymlink != 0 {
					continue
				}
				if err := copyRawZipEntry(nzw, f, cpBuf); err != nil {
					b.Fatal(err)
				}
			}
			_ = nzw.Close()
			_ = nf.Close()
			_ = zr.Close()
		}
		b.ReportAllocs()
		b.ResetTimer()
		var lastSize int64
		for i := 0; i < b.N; i++ {
			work := filepath.Join(dir, fmt.Sprintf("fast_work_%d", i))
			_ = os.RemoveAll(work)
			_ = os.Remove(outIPA)
			zr, wra, closeZip, err := openBufferedZipReader(noSymIPA)
			if err != nil {
				b.Fatal(err)
			}
			ins, err := inspectIPABundles(zr, "com.example.bench")
			if err != nil {
				_ = closeZip()
				b.Fatal(err)
			}
			sentinel := time.Now().Add(-time.Hour).Truncate(time.Second)
			wra.bypass.Store(true)
			alwaysVerify, machOs, err := extractAppBundleForSigning(context.Background(), zr, work, ins.mainAppDir, ins.executables, sentinel)
			wra.bypass.Store(false)
			if err != nil {
				_ = closeZip()
				b.Fatal(err)
			}
			// Simulate zsign writing updated profiles & CodeResources in place.
			newMainProf := bytes.Repeat([]byte("new-provisioning-profile-"), 420)
			newExtProf := bytes.Repeat([]byte("new-ext-profile-"), 320)
			if err := os.WriteFile(filepath.Join(work, "Payload/BenchmarkApp.app/embedded.mobileprovision"), newMainProf, 0o644); err != nil {
				b.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(work, "Payload/BenchmarkApp.app/_CodeSignature/CodeResources"), bytes.Repeat([]byte("<key>f</key><data>CCCC</data>\n"), 2050), 0o644); err != nil {
				b.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(work, "Payload/BenchmarkApp.app/PlugIns/Widget.appex/embedded.mobileprovision"), newExtProf, 0o644); err != nil {
				b.Fatal(err)
			}
			expectedProfs := map[string][]byte{
				"com.example.bench":        newMainProf,
				"com.example.bench.widget": newExtProf,
			}
			scan, err := scanAndVerifySignedBundle(context.Background(), zr, work, ins.mainAppDir, "com.example.bench", expectedProfs, sentinel, alwaysVerify)
			if err != nil {
				_ = closeZip()
				b.Fatal(err)
			}
			_, sz, err := repackSignedIPAReaderWithScan(context.Background(), zr, work, outIPA, ins.mainAppDir+"/", scan.modified, scan)
			_ = closeZip()
			if err != nil {
				b.Fatal(err)
			}
			signedMachOs := make(map[string]bool, len(machOs))
			for name := range machOs {
				if scan.diskEntries[name] != nil {
					signedMachOs[name] = true
				}
			}
			if err := verifyRepackedIPAIntegrity(outIPA, ins, expectedProfs, signedMachOs); err != nil {
				b.Fatal(err)
			}
			lastSize = sz
			_ = os.RemoveAll(work)
		}
		b.ReportMetric(float64(lastSize)/(1024*1024), "out_MB")
	})
}

type signingTestFixture struct {
	tmp         string
	binDir      string
	signDir     string
	profilesDir string
	uploadDir   string
	realOpenSSL string
	certDER     []byte
	bundleID    string
	oldProf     []byte
	newProf     []byte
	inputIPA    string
	legacyOut   string
}

func newSigningTestFixture(t *testing.T, bundleID string) *signingTestFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell mock scripts require POSIX environment")
	}
	realOpenSSL, err := exec.LookPath("openssl")
	if err != nil {
		t.Skip("openssl binary not available")
	}
	resetIOSIdentityCache()
	t.Cleanup(resetIOSIdentityCache)

	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	signDir := filepath.Join(tmp, "materials")
	profilesDir := filepath.Join(signDir, "profiles")
	uploadDir := filepath.Join(tmp, "uploads")
	for _, d := range []string{binDir, profilesDir, uploadDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	pemBundle, certDER := generateTestSigningIdentity(t, time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour))
	pemPath := filepath.Join(tmp, "id.pem")
	if err := os.WriteFile(pemPath, pemBundle, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(signDir, "password"), []byte("pw"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(realOpenSSL, "pkcs12", "-export", "-in", pemPath, "-passout", "pass:pw", "-out", filepath.Join(signDir, "distribution.p12")).CombinedOutput(); err != nil {
		t.Fatalf("create p12: %v\n%s", err, out)
	}

	exp := time.Now().Add(24 * time.Hour)
	oldProf := buildTestMobileProvision(t, bundleID, certDER, []string{"00008110-OLD"}, exp)
	newProf := buildTestMobileProvision(t, bundleID, certDER, []string{"00008110-OLD", "00008110-NEW"}, exp)
	if err := os.WriteFile(filepath.Join(profilesDir, bundleID+".mobileprovision"), newProf, 0o600); err != nil {
		t.Fatal(err)
	}

	inputIPA := filepath.Join(uploadDir, "app.ipa")
	{
		f, err := os.Create(inputIPA)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(f)
		writeZipEntryForTest(t, zw, "Payload/App.app/Info.plist", buildTestInfoPlist(bundleID, "App"), 0o644, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/App", makeMachOBytes(2048, 0x11), 0o755, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/embedded.mobileprovision", oldProf, 0o644, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/Frameworks/Sub.framework/Sub", makeMachOBytes(1024, 0x22), 0o755, zip.Deflate)
		_ = zw.Close()
		_ = f.Close()
	}

	legacyOut := filepath.Join(tmp, "legacy_signed.ipa")
	{
		f, err := os.Create(legacyOut)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(f)
		writeZipEntryForTest(t, zw, "Payload/App.app/Info.plist", buildTestInfoPlist(bundleID, "App"), 0o644, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/App", makeMachOBytes(2048, 0x77), 0o755, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/embedded.mobileprovision", newProf, 0o644, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/_CodeSignature/CodeResources", []byte("legacy-code-resources"), 0o644, zip.Deflate)
		writeZipEntryForTest(t, zw, "Payload/App.app/Frameworks/Sub.framework/Sub", makeMachOBytes(1024, 0x88), 0o755, zip.Deflate)
		_ = zw.Close()
		_ = f.Close()
	}

	return &signingTestFixture{
		tmp:         tmp,
		binDir:      binDir,
		signDir:     signDir,
		profilesDir: profilesDir,
		uploadDir:   uploadDir,
		realOpenSSL: realOpenSSL,
		certDER:     certDER,
		bundleID:    bundleID,
		oldProf:     oldProf,
		newProf:     newProf,
		inputIPA:    inputIPA,
		legacyOut:   legacyOut,
	}
}

func TestIOSResignKillSwitchBypassesFastPath(t *testing.T) {
	for _, envVal := range []string{"0", "false"} {
		t.Run("AOTA_IOS_RESIGN_FAST_ZIP="+envVal, func(t *testing.T) {
			fx := newSigningTestFixture(t, "com.example.killswitch")
			t.Setenv("AOTA_IOS_RESIGN_FAST_ZIP", envVal)

			db := openEventsTestDB(t)
			cfg := config.Default()
			cfg.Server.SigningDir = filepath.Join(fx.tmp, "signing_root")
			variantID := "var_kill_" + envVal
			variantDir := filepath.Join(cfg.Server.SigningDir, variantID)
			if err := os.MkdirAll(filepath.Dir(variantDir), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(fx.signDir, variantDir); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(variantDir, "policy.json"), []byte(`{"platform":"ios","identifier":"com.example.killswitch"}`), 0o600); err != nil {
				t.Fatal(err)
			}

			origSHA, origSize, err := hashReleaseFile(fx.inputIPA)
			if err != nil {
				t.Fatal(err)
			}
			prod := store.Product{ID: "prd_ks_" + envVal, Slug: "ks-" + envVal, Name: "KS", Published: true}
			v := store.Variant{ID: variantID, ProductID: prod.ID, Platform: "ios", Identifier: fx.bundleID, Published: true}
			rel := store.Release{
				ID: "rel_ks_" + envVal, VariantID: variantID, Version: "1.0", Build: 1,
				FileName: "app.ipa", FileExt: ".ipa",
				StoragePath: filepath.ToSlash(fx.inputIPA), SHA256: origSHA, SizeBytes: origSize,
			}
			oldDBProf := parseProvisioningProfileToStore(rel.ID, fx.oldProf)
			for _, rec := range []any{&prod, &v, &rel, oldDBProf} {
				if err := db.Create(rec).Error; err != nil {
					t.Fatal(err)
				}
			}

			opensslLog := filepath.Join(fx.tmp, "openssl.log")
			zsignLog := filepath.Join(fx.tmp, "zsign.log")
			if err := os.WriteFile(filepath.Join(fx.binDir, "openssl"), []byte(fmt.Sprintf("#!/bin/sh\necho \"$@\" >> %q\nexec %q \"$@\"\n", opensslLog, fx.realOpenSSL)), 0o755); err != nil {
				t.Fatal(err)
			}
			// Fail immediately if directory mode (without -o) is ever invoked.
			zsignScript := fmt.Sprintf(`#!/bin/sh
set -eu
echo "$@" >> %q
out=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -k|-t|-z|-m) shift 2 ;;
    -f) echo "kill-switch violated: -f directory mode invoked" >&2; exit 9 ;;
    *) shift ;;
  esac
done
[ -n "$out" ] || { echo "kill-switch violated: missing -o" >&2; exit 10; }
cp %q "$out"
`, zsignLog, fx.legacyOut)
			if err := os.WriteFile(filepath.Join(fx.binDir, "zsign"), []byte(zsignScript), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", fx.binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			if err := resignIOSRelease(context.Background(), db, cfg, rel); err != nil {
				t.Fatalf("resignIOSRelease with kill-switch=%s failed: %v", envVal, err)
			}
			if got := countNonEmptyLines(t, zsignLog); got != 1 {
				t.Fatalf("expected 1 legacy zsign call (fast-path bypassed), got %d", got)
			}
			opensslCount1 := countNonEmptyLines(t, opensslLog)
			if opensslCount1 != 2 {
				t.Fatalf("expected 2 openssl calls on cold cache, got %d", opensslCount1)
			}

			var updated store.Release
			if err := db.First(&updated, "id = ?", rel.ID).Error; err != nil {
				t.Fatal(err)
			}
			diskSHA, diskSize, err := hashReleaseFile(fx.inputIPA)
			if err != nil {
				t.Fatal(err)
			}
			if updated.SHA256 != diskSHA || updated.SizeBytes != diskSize {
				t.Fatalf("DB hash/size = (%s, %d), want (%s, %d)", updated.SHA256, updated.SizeBytes, diskSHA, diskSize)
			}
			var dbProf store.ProvisioningProfile
			if err := db.First(&dbProf, "release_id = ?", rel.ID).Error; err != nil {
				t.Fatal(err)
			}
			if !listsUDIDs(dbProf.ProvisionedDevices, []string{"00008110-NEW"}) {
				t.Fatalf("DB profile missing new UDID: %s", dbProf.ProvisionedDevices)
			}

			// Verify iosIdentityCache stays active even with kill-switch disabled.
			thirdProf := buildTestMobileProvision(t, fx.bundleID, fx.certDER, []string{"00008110-OLD", "00008110-NEW", "00008110-THIRD"}, time.Now().Add(24*time.Hour))
			if err := os.WriteFile(filepath.Join(variantDir, "profiles", fx.bundleID+".mobileprovision"), thirdProf, 0o600); err != nil {
				t.Fatal(err)
			}
			// Update legacyOut to embed thirdProf for 2nd resign.
			{
				f, err := os.Create(fx.legacyOut)
				if err != nil {
					t.Fatal(err)
				}
				zw := zip.NewWriter(f)
				writeZipEntryForTest(t, zw, "Payload/App.app/Info.plist", buildTestInfoPlist(fx.bundleID, "App"), 0o644, zip.Deflate)
				writeZipEntryForTest(t, zw, "Payload/App.app/App", makeMachOBytes(2048, 0x99), 0o755, zip.Deflate)
				writeZipEntryForTest(t, zw, "Payload/App.app/embedded.mobileprovision", thirdProf, 0o644, zip.Deflate)
				_ = zw.Close()
				_ = f.Close()
			}
			if err := resignIOSRelease(context.Background(), db, cfg, updated); err != nil {
				t.Fatalf("2nd resignIOSRelease with kill-switch=%s failed: %v", envVal, err)
			}
			if got := countNonEmptyLines(t, opensslLog); got != opensslCount1 {
				t.Fatalf("expected iosIdentityCache hit (0 extra openssl calls) under kill-switch, got %d -> %d", opensslCount1, got)
			}
		})
	}
}

func TestIOSResignFastPathSelfHealingFallback(t *testing.T) {
	t.Run("arbitrary_directory_zsign_failure_auto_recovers", func(t *testing.T) {
		fx := newSigningTestFixture(t, "com.example.heal1")
		zsignLog := filepath.Join(fx.tmp, "zsign.log")
		// Fails in directory mode with an arbitrary error (NOT mentioning -o),
		// succeeds in legacy -o mode.
		zsignScript := fmt.Sprintf(`#!/bin/sh
set -eu
echo "$@" >> %q
out=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -k|-t|-z|-m) shift 2 ;;
    -f) shift ;;
    *) shift ;;
  esac
done
if [ -z "$out" ]; then
  echo "simulated unexpected directory-mode crash" >&2
  exit 42
fi
cp %q "$out"
`, zsignLog, fx.legacyOut)
		if err := os.WriteFile(filepath.Join(fx.binDir, "zsign"), []byte(zsignScript), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", fx.binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		outIPA := filepath.Join(fx.uploadDir, "out.ipa")
		res, err := signPackageTo(context.Background(), "ios", fx.inputIPA, outIPA, releaseSigningPolicy{Platform: "ios", Identifier: fx.bundleID}, fx.signDir, nil, nil)
		if err != nil {
			t.Fatalf("expected self-healing fallback to succeed, got err=%v", err)
		}
		if !res.Replaced {
			t.Fatal("expected Replaced=true")
		}
		if got := countNonEmptyLines(t, zsignLog); got != 2 {
			t.Fatalf("expected 2 zsign calls (1 fast-path failure + 1 legacy recovery), got %d", got)
		}
		if !bytes.Equal(readZipBytesForTest(t, readZipMapForTest(t, outIPA)["Payload/App.app/embedded.mobileprovision"]), fx.newProf) {
			t.Fatal("recovered output IPA missing expected profile")
		}
	})

	t.Run("post_repack_missing_code_resources_triggers_fallback", func(t *testing.T) {
		fx := newSigningTestFixture(t, "com.example.heal2")
		zsignLog := filepath.Join(fx.tmp, "zsign.log")
		// Directory mode writes embedded.mobileprovision and exits 0, BUT omits
		// _CodeSignature/CodeResources; verifyRepackedIPAIntegrity must catch
		// it and self-heal via legacy -o!
		zsignScript := fmt.Sprintf(`#!/bin/sh
set -eu
echo "$@" >> %q
out=""
prov=""
target=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -m) prov="$2"; shift 2 ;;
    -k|-t|-z) shift 2 ;;
    -f) shift ;;
    *) target="$1"; shift ;;
  esac
done
if [ -z "$out" ]; then
  cp "$prov" "$target/embedded.mobileprovision"
  exit 0
fi
cp %q "$out"
`, zsignLog, fx.legacyOut)
		if err := os.WriteFile(filepath.Join(fx.binDir, "zsign"), []byte(zsignScript), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", fx.binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		outIPA := filepath.Join(fx.uploadDir, "out.ipa")
		res, err := signPackageTo(context.Background(), "ios", fx.inputIPA, outIPA, releaseSigningPolicy{Platform: "ios", Identifier: fx.bundleID}, fx.signDir, nil, nil)
		if err != nil {
			t.Fatalf("expected post-repack integrity fallback to succeed, got err=%v", err)
		}
		if !res.Replaced {
			t.Fatal("expected Replaced=true")
		}
		if got := countNonEmptyLines(t, zsignLog); got != 2 {
			t.Fatalf("expected 2 zsign calls (fast-path failed post-repack check + legacy recovery), got %d", got)
		}
		outMap := readZipMapForTest(t, outIPA)
		if outMap["Payload/App.app/_CodeSignature/CodeResources"] == nil {
			t.Fatal("legacy fallback output missing _CodeSignature/CodeResources")
		}
	})

	t.Run("post_repack_empty_macho_triggers_fallback", func(t *testing.T) {
		fx := newSigningTestFixture(t, "com.example.heal3")
		zsignLog := filepath.Join(fx.tmp, "zsign.log")
		// Directory mode writes profile and CodeResources, but truncates Sub
		// Mach-O binary to 0 bytes; verifyRepackedIPAIntegrity must catch it
		// and self-heal via legacy -o!
		zsignScript := fmt.Sprintf(`#!/bin/sh
set -eu
echo "$@" >> %q
out=""
prov=""
target=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -m) prov="$2"; shift 2 ;;
    -k|-t|-z) shift 2 ;;
    -f) shift ;;
    *) target="$1"; shift ;;
  esac
done
if [ -z "$out" ]; then
  cp "$prov" "$target/embedded.mobileprovision"
  mkdir -p "$target/_CodeSignature"
  printf 'code-res' > "$target/_CodeSignature/CodeResources"
  : > "$target/Frameworks/Sub.framework/Sub"
  exit 0
fi
cp %q "$out"
`, zsignLog, fx.legacyOut)
		if err := os.WriteFile(filepath.Join(fx.binDir, "zsign"), []byte(zsignScript), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", fx.binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		outIPA := filepath.Join(fx.uploadDir, "out.ipa")
		if _, err := signPackageTo(context.Background(), "ios", fx.inputIPA, outIPA, releaseSigningPolicy{Platform: "ios", Identifier: fx.bundleID}, fx.signDir, nil, nil); err != nil {
			t.Fatalf("expected empty-Mach-O integrity fallback to succeed, got err=%v", err)
		}
		if got := countNonEmptyLines(t, zsignLog); got != 2 {
			t.Fatalf("expected 2 zsign calls (fast-path empty-Mach-O caught + legacy recovery), got %d", got)
		}
		if sz := readZipMapForTest(t, outIPA)["Payload/App.app/Frameworks/Sub.framework/Sub"].UncompressedSize64; sz == 0 {
			t.Fatal("expected non-empty Mach-O from legacy recovery")
		}
	})
}

func TestIOSResignSecurityRejectionNotBypassedByFallback(t *testing.T) {
	t.Run("uploaded_ipa_symlink_rejected_before_any_zsign", func(t *testing.T) {
		fx := newSigningTestFixture(t, "com.example.sec1")
		symIPA := filepath.Join(fx.uploadDir, "symlink.ipa")
		{
			f, err := os.Create(symIPA)
			if err != nil {
				t.Fatal(err)
			}
			zw := zip.NewWriter(f)
			writeZipEntryForTest(t, zw, "Payload/App.app/Info.plist", buildTestInfoPlist(fx.bundleID, "App"), 0o644, zip.Deflate)
			writeZipEntryForTest(t, zw, "Payload/App.app/App", makeMachOBytes(512, 1), 0o755, zip.Deflate)
			writeZipEntryForTest(t, zw, "Payload/App.app/embedded.mobileprovision", fx.oldProf, 0o644, zip.Deflate)
			writeZipEntryForTest(t, zw, "Payload/App.app/escape", []byte("../../etc/passwd"), os.ModeSymlink|0o777, zip.Store)
			_ = zw.Close()
			_ = f.Close()
		}
		zsignLog := filepath.Join(fx.tmp, "zsign.log")
		if err := os.WriteFile(filepath.Join(fx.binDir, "zsign"), []byte(fmt.Sprintf("#!/bin/sh\necho \"$@\" >> %q\ncp %q \"$out\" 2>/dev/null || exit 0\n", zsignLog, fx.legacyOut)), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", fx.binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		outIPA := filepath.Join(fx.uploadDir, "out.ipa")
		_, err := signPackageTo(context.Background(), "ios", symIPA, outIPA, releaseSigningPolicy{Platform: "ios", Identifier: fx.bundleID}, fx.signDir, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "unsupported archive entry") {
			t.Fatalf("expected symlink security rejection, got err=%v", err)
		}
		if _, statErr := os.Stat(zsignLog); !os.IsNotExist(statErr) {
			t.Fatal("zsign must never be invoked for an IPA containing disallowed symlinks")
		}
	})

	t.Run("symlink_injected_during_directory_sign_does_not_fallback", func(t *testing.T) {
		fx := newSigningTestFixture(t, "com.example.sec2")
		zsignLog := filepath.Join(fx.tmp, "zsign.log")
		// Directory mode injects a symlink inside the bundle; fast-path must
		// reject with errFastPathSecurityRejection and MUST NOT fall back to -o.
		zsignScript := fmt.Sprintf(`#!/bin/sh
set -eu
echo "$@" >> %q
out=""
prov=""
target=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -m) prov="$2"; shift 2 ;;
    -k|-t|-z) shift 2 ;;
    -f) shift ;;
    *) target="$1"; shift ;;
  esac
done
if [ -z "$out" ]; then
  cp "$prov" "$target/embedded.mobileprovision"
  ln -s /etc/passwd "$target/evil_link"
  exit 0
fi
cp %q "$out"
`, zsignLog, fx.legacyOut)
		if err := os.WriteFile(filepath.Join(fx.binDir, "zsign"), []byte(zsignScript), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", fx.binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		outIPA := filepath.Join(fx.uploadDir, "out.ipa")
		_, err := signPackageTo(context.Background(), "ios", fx.inputIPA, outIPA, releaseSigningPolicy{Platform: "ios", Identifier: fx.bundleID}, fx.signDir, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "unsupported archive entry") {
			t.Fatalf("expected errFastPathSecurityRejection, got err=%v", err)
		}
		if got := countNonEmptyLines(t, zsignLog); got != 1 {
			t.Fatalf("security rejection must NOT fall back to legacy zsign -o; expected 1 zsign call, got %d", got)
		}
		if _, statErr := os.Stat(outIPA); !os.IsNotExist(statErr) {
			t.Fatal("output IPA must not be written after security rejection")
		}
	})
}
