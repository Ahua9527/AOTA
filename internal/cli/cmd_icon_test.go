package cli

import (
	"archive/zip"
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"howett.net/plist"
)

func makeCLITestPNG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func makeCLITestIPA(t *testing.T, path string, version, build string, iconBytes []byte) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create ipa: %v", err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	plistBytes, err := plist.Marshal(map[string]any{
		"CFBundleDisplayName":        "CineDemo",
		"CFBundleIdentifier":         "com.example.cinedemo",
		"CFBundleShortVersionString": version,
		"CFBundleVersion":            build,
		"CFBundleIcons": map[string]any{
			"CFBundlePrimaryIcon": map[string]any{
				"CFBundleIconFiles": []string{"AppIcon60x60"},
			},
		},
	}, plist.XMLFormat)
	if err != nil {
		t.Fatalf("marshal plist: %v", err)
	}
	w, err := zw.Create("Payload/CineDemo.app/Info.plist")
	if err != nil {
		t.Fatalf("create plist entry: %v", err)
	}
	_, _ = w.Write(plistBytes)
	iw, err := zw.Create("Payload/CineDemo.app/AppIcon60x60@2x.png")
	if err != nil {
		t.Fatalf("create icon entry: %v", err)
	}
	_, _ = iw.Write(iconBytes)
	if err := zw.Close(); err != nil {
		t.Fatalf("close ipa: %v", err)
	}
}

func TestCLIProductIconUploadRefreshAndForceUpdate(t *testing.T) {
	ts, workDir := startTestAOTAServer(t)
	t.Setenv("AOTA_SERVER", ts.URL)
	t.Setenv("AOTA_UPLOAD_URL", ts.URL)
	t.Setenv("AOTA_TOKEN", "test-admin-token")
	t.Setenv("AOTA_CONFIG", filepath.Join(workDir, "cli-config.json"))

	ipa1Path := filepath.Join(workDir, "CineDemo-1.0.0.ipa")
	makeCLITestIPA(t, ipa1Path, "1.0.0", "1", makeCLITestPNG(t, 120, 120, color.RGBA{R: 20, G: 130, B: 230, A: 255}))

	// 1. Publish initial iOS IPA.
	code, res, _, stderr := runCLI(t, "", "release", "publish", "--product", "cinedemo", "--product-name", "CineDemo", "--create-missing", "--public", "--json", ipa1Path)
	if code != 0 || res["ok"] != true {
		t.Fatalf("initial publish failed: code=%d res=%v stderr=%s", code, res, stderr)
	}
	data := res["data"].(map[string]any)
	variantID := data["results"].([]any)[0].(map[string]any)["variant_id"].(string)

	// 2. Upload custom icon via `aota product icon --file`.
	customPath := filepath.Join(workDir, "custom-icon.png")
	if err := os.WriteFile(customPath, makeCLITestPNG(t, 256, 256, color.RGBA{R: 240, G: 80, B: 40, A: 255}), 0o600); err != nil {
		t.Fatal(err)
	}
	code, res, _, stderr = runCLI(t, "", "product", "icon", "cinedemo", "--file", customPath, "--json")
	if code != 0 || res["ok"] != true {
		t.Fatalf("product icon --file failed: code=%d res=%v stderr=%s", code, res, stderr)
	}
	iconData := res["data"].(map[string]any)
	if iconData["icon_custom"] != true || iconData["width"].(float64) != 256 || iconData["height"].(float64) != 256 {
		t.Fatalf("unexpected product icon --file result: %v", iconData)
	}

	// 3. Upload Build 2 with --update-icon to override custom icon.
	ipa2Path := filepath.Join(workDir, "CineDemo-1.0.1.ipa")
	makeCLITestIPA(t, ipa2Path, "1.0.1", "2", makeCLITestPNG(t, 180, 180, color.RGBA{R: 50, G: 200, B: 90, A: 255}))
	code, res, _, stderr = runCLI(t, "", "release", "upload", ipa2Path, "--variant", variantID, "--update-icon", "--json")
	if code != 0 || res["ok"] != true {
		t.Fatalf("release upload --update-icon failed: code=%d res=%v stderr=%s", code, res, stderr)
	}

	// 4. Refresh icon via `aota product icon --refresh` and verify it extracts Build 2's 180x180 PNG.
	code, res, _, stderr = runCLI(t, "", "product", "icon", "cinedemo", "--refresh", "--json")
	if code != 0 || res["ok"] != true {
		t.Fatalf("product icon --refresh failed: code=%d res=%v stderr=%s", code, res, stderr)
	}
	refreshData := res["data"].(map[string]any)
	if refreshData["icon_custom"] != false || refreshData["build"].(float64) != 2 || refreshData["width"].(float64) != 180 || refreshData["height"].(float64) != 180 {
		t.Fatalf("unexpected product icon --refresh result: %v", refreshData)
	}
}
