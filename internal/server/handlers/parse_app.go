package handlers

import (
	"archive/zip"
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"crypto/sha1"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	_ "image/jpeg"
	"image/png"
	"io"
	"math"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/avast/apkparser"
	lzfse "github.com/blacktop/lzfse-cgo"
	"github.com/gin-gonic/gin"
	"github.com/srwiley/oksvg"
	"github.com/srwiley/rasterx"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
	"howett.net/plist"
)

const (
	maxArchiveMemberBytes = 16 << 20
	maxIconDim            = 4096
)

var (
	reAPKLauncherIcon = regexp.MustCompile(`^res/(mipmap|drawable)[^/]*/(ic_?launcher(?:_round|_foreground|_monochrome)?|launcher|appicon|icon)[^/]*\.(png|webp|jpg|jpeg)$`)
	reAPKAnyResImg    = regexp.MustCompile(`^res/(mipmap|drawable)[^/]*/[^/]*\.(png|webp|jpg|jpeg)$`)
	reAPKAdaptiveXML  = regexp.MustCompile(`^res/(mipmap|drawable)-anydpi-v26/[^/]+\.xml$`)
	reAPKLauncherVec  = regexp.MustCompile(`^res/(mipmap|drawable)[^/]*/(ic_?launcher(?:_round|_foreground|_monochrome)?|launcher|appicon|icon)[^/]*\.xml$`)
	reAPKRootImg      = regexp.MustCompile(`^res/[^/]+\.(png|jpg|jpeg|webp)$`)
	reAPKAssetImg     = regexp.MustCompile(`^assets/.*/(ic_?launcher[^/]*|appicon[^/]*|icon[^/]*|logo[^/]*)\.(png|jpg|jpeg|webp)$`)
)

func ParseAppInfo() gin.HandlerFunc {
	return func(c *gin.Context) {
		file, err := c.FormFile("app_file")
		if err != nil {
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "missing app_file")
			return
		}
		var result gin.H
		switch strings.ToLower(filepath.Ext(file.Filename)) {
		case ".apk":
			if src, e := file.Open(); e != nil {
				err = e
			} else {
				defer src.Close()
				if zr, ze := zip.NewReader(src, file.Size); ze != nil {
					err = fmt.Errorf("failed to open APK: %w", ze)
				} else {
					result, err = parseAPKFromZip(zr, file.Filename, file.Size)
				}
			}
		case ".ipa":
			if src, e := file.Open(); e != nil {
				err = e
			} else {
				defer src.Close()
				if zr, ze := zip.NewReader(src, file.Size); ze != nil {
					err = fmt.Errorf("failed to read IPA: %w", ze)
				} else {
					result, err = parseIPAFromZip(zr, file.Filename, file.Size)
				}
			}
		default:
			errJSON(c, http.StatusBadRequest, "BAD_REQUEST", "unsupported file type, must be .apk or .ipa")
			return
		}
		if err != nil {
			errJSON(c, http.StatusInternalServerError, "PARSE_ERROR", err.Error())
			return
		}
		okJSON(c, http.StatusOK, result)
	}
}

func readZipLimited(f *zip.File, maxSize int64) []byte {
	if f == nil || f.UncompressedSize64 > uint64(maxSize) {
		return nil
	}
	rc, err := f.Open()
	if err != nil {
		return nil
	}
	defer rc.Close()
	if f.UncompressedSize64 > 0 {
		n := int(f.UncompressedSize64)
		buf := make([]byte, n+1)
		readN, err := io.ReadFull(rc, buf)
		if err == io.ErrUnexpectedEOF || err == io.EOF {
			if int64(readN) <= maxSize {
				return buf[:readN]
			}
			return nil
		}
		if err != nil || int64(readN) > maxSize {
			return nil
		}
		rest, err := io.ReadAll(io.LimitReader(rc, maxSize-int64(readN)+1))
		if err != nil || int64(readN)+int64(len(rest)) > maxSize {
			return nil
		}
		return append(buf[:readN], rest...)
	}
	data, err := io.ReadAll(io.LimitReader(rc, maxSize+1))
	if err != nil || int64(len(data)) > maxSize {
		return nil
	}
	return data
}

func indexZipFiles(files []*zip.File) map[string]*zip.File {
	idx := make(map[string]*zip.File, len(files))
	for _, f := range files {
		idx[f.Name] = f
	}
	return idx
}

func normResBase(ref string) string {
	s := strings.TrimPrefix(strings.TrimSpace(ref), "@")
	if i := strings.LastIndex(s, "/"); i >= 0 {
		s = s[i+1:]
	}
	if i := strings.LastIndex(s, "."); i >= 0 {
		s = s[:i]
	}
	return strings.ToLower(s)
}

func parseAPKFromPath(path, origFilename string, fileSize int64) (gin.H, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, fmt.Errorf("failed to open APK: %w", err)
	}
	defer zr.Close()
	return parseAPKFromZip(&zr.Reader, origFilename, fileSize)
}

func parseAPKResourceTable(f *zip.File) (table *apkparser.ResourceTable) {
	if f == nil || f.UncompressedSize64 > maxArchiveMemberBytes {
		return nil
	}
	rc, err := f.Open()
	if err != nil {
		return nil
	}
	defer rc.Close()
	defer func() {
		if recover() != nil {
			table = nil
		}
	}()
	br := bufio.NewReaderSize(io.LimitReader(rc, maxArchiveMemberBytes), 32<<10)
	t, err := apkparser.ParseResourceTable(br)
	if err != nil {
		return nil
	}
	return t
}

func parseAPKManifestXML(f *zip.File, table *apkparser.ResourceTable) (xmlBytes []byte, err error) {
	if f == nil || f.UncompressedSize64 > maxArchiveMemberBytes {
		return nil, fmt.Errorf("AndroidManifest.xml not found or too large")
	}
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	defer func() {
		if r := recover(); r != nil {
			xmlBytes = nil
			err = fmt.Errorf("manifest panic: %v", r)
		}
	}()
	var buf bytes.Buffer
	enc := xml.NewEncoder(&buf)
	br := bufio.NewReaderSize(io.LimitReader(rc, maxArchiveMemberBytes), 16<<10)
	if err := apkparser.ParseXml(br, enc, table); err != nil {
		return nil, err
	}
	if err := enc.Flush(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func parseAPKFromZip(zr *zip.Reader, origFilename string, fileSize int64) (gin.H, error) {
	idx := indexZipFiles(zr.File)
	table := parseAPKResourceTable(idx["resources.arsc"])

	var manifestBytes []byte
	var manErr error
	if mf := idx["AndroidManifest.xml"]; mf != nil {
		manifestBytes, manErr = parseAPKManifestXML(mf, table)
	} else {
		manErr = fmt.Errorf("AndroidManifest.xml not found")
	}
	if manErr != nil {
		// Handle APKs with duplicate AndroidManifest.xml entries (matching apkparser).
		for _, f := range zr.File {
			if f.Name != "AndroidManifest.xml" || f == idx["AndroidManifest.xml"] {
				continue
			}
			if b, err := parseAPKManifestXML(f, table); err == nil {
				manifestBytes, manErr = b, nil
				break
			}
		}
	}
	if manErr != nil {
		return nil, fmt.Errorf("failed to parse AndroidManifest.xml: %w", manErr)
	}

	var man struct {
		Package     string `xml:"package,attr"`
		VersionName string `xml:"versionName,attr"`
		VersionCode int    `xml:"versionCode,attr"`
		UsesSDK     struct {
			MinSDK    string `xml:"minSdkVersion,attr"`
			TargetSDK string `xml:"targetSdkVersion,attr"`
		} `xml:"uses-sdk"`
		Application struct {
			Label     string `xml:"label,attr"`
			Icon      string `xml:"icon,attr"`
			RoundIcon string `xml:"roundIcon,attr"`
		} `xml:"application"`
	}
	if err := xml.Unmarshal(manifestBytes, &man); err != nil {
		return nil, err
	}
	appLabel := man.Application.Label
	if appLabel == "" && man.Package != "" {
		parts := strings.Split(man.Package, ".")
		if last := parts[len(parts)-1]; last != "" {
			appLabel = strings.ToUpper(last[:1]) + last[1:]
		}
	}
	res := gin.H{"platform": "android", "package_name": man.Package, "version_name": man.VersionName, "version_code": man.VersionCode, "app_name": appLabel, "file_size": fileSize, "file_name": origFilename}
	if man.UsesSDK.MinSDK != "" {
		res["min_sdk"] = "Android " + man.UsesSDK.MinSDK
	}
	if man.UsesSDK.TargetSDK != "" {
		res["target_sdk"] = "Android " + man.UsesSDK.TargetSDK
	}
	iconRef := coalesceFirstNonEmpty(man.Application.Icon, man.Application.RoundIcon)
	icon := extractAPKIconByRef(zr, idx, table, iconRef)
	if icon == "" {
		icon = extractAPKIconHeuristicFromReader(zr, idx, table)
	}
	if icon != "" {
		res["icon_base64"] = icon
	}
	return res, nil
}

func findBestAPKResImg(zr *zip.Reader, base string) *zip.File {
	var best *zip.File
	for _, f := range zr.File {
		low := strings.ToLower(f.Name)
		if !strings.HasPrefix(low, "res/mipmap") && !strings.HasPrefix(low, "res/drawable") {
			continue
		}
		file := filepath.Base(low)
		ext := filepath.Ext(file)
		if strings.TrimSuffix(file, ext) == base && (ext == ".png" || ext == ".webp" || ext == ".jpg" || ext == ".jpeg") && (best == nil || f.UncompressedSize64 > best.UncompressedSize64) {
			best = f
		}
	}
	return best
}

func extractAPKIconByRef(zr *zip.Reader, idx map[string]*zip.File, table *apkparser.ResourceTable, iconRef string) string {
	// The manifest parser resolves the icon to a file such as res/BW.xml. With
	// shortened resource names (aapt2 --shorten-resource-paths) that path is the
	// only way to find it.
	if f := idx[iconRef]; f != nil && strings.HasPrefix(iconRef, "res/") {
		if !strings.HasSuffix(strings.ToLower(iconRef), ".xml") {
			if s := imageToBase64(readZipLimited(f, maxArchiveMemberBytes)); s != "" {
				return s
			}
		} else if img := loadDrawableImage(zr, idx, table, iconRef, maxProductIconDim, 0); img != nil {
			return encodePNGDataURL(img)
		}
	}
	base := normResBase(iconRef)
	if base == "" {
		return ""
	}
	if s := imageToBase64(readZipLimited(findBestAPKResImg(zr, base), maxArchiveMemberBytes)); s != "" {
		return s
	}
	return extractAPKIconFromAdaptiveXML(zr, idx, table, base)
}

// apkXML returns f as text XML. Built APKs store compiled XML, which is decoded
// with the resource table: references then read as res/ paths and colors as
// decimal ARGB.
func apkXML(f *zip.File, table *apkparser.ResourceTable) []byte {
	data := readZipLimited(f, maxArchiveMemberBytes)
	if len(data) < 2 || data[0] != 0x03 || data[1] != 0x00 {
		return data
	}
	var buf bytes.Buffer
	enc := xml.NewEncoder(&buf)
	if apkparser.ParseXml(bytes.NewReader(data), enc, table) != nil || enc.Flush() != nil {
		return nil
	}
	return buf.Bytes()
}

func extractAPKIconHeuristic(apkPath string) string {
	zr, err := zip.OpenReader(apkPath)
	if err != nil {
		return ""
	}
	defer zr.Close()
	return extractAPKIconHeuristicFromReader(&zr.Reader, indexZipFiles(zr.File), nil)
}

// peekPNGDims parses width and height from the first 64 bytes of a standard
// PNG or Apple CgBI PNG without reading or decompressing the image payload.
func peekPNGDims(hdr []byte) (int, int, bool) {
	if len(hdr) < 24 || string(hdr[:8]) != pngSignature {
		return 0, 0, false
	}
	for p := 8; p+12 <= len(hdr); {
		clen := int(binary.BigEndian.Uint32(hdr[p : p+4]))
		typ := string(hdr[p+4 : p+8])
		switch typ {
		case "IHDR":
			if clen < 8 || p+16 > len(hdr) {
				return 0, 0, false
			}
			w := int(binary.BigEndian.Uint32(hdr[p+8 : p+12]))
			h := int(binary.BigEndian.Uint32(hdr[p+12 : p+16]))
			if w <= 0 || h <= 0 || w > maxIconDim || h > maxIconDim {
				return 0, 0, false
			}
			return w, h, true
		case "CgBI":
			if clen < 0 || clen > 40 {
				return 0, 0, false
			}
			p += 12 + clen
		default:
			return 0, 0, false
		}
	}
	return 0, 0, false
}

func peekZipImageDims(f *zip.File) (int, int, bool) {
	if f == nil || f.UncompressedSize64 < 24 || f.UncompressedSize64 > maxArchiveMemberBytes {
		return 0, 0, false
	}
	rc, err := f.Open()
	if err != nil {
		return 0, 0, false
	}
	defer rc.Close()

	var hdr [64]byte
	n, err := io.ReadFull(rc, hdr[:])
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return 0, 0, false
	}
	if w, h, ok := peekPNGDims(hdr[:n]); ok {
		return w, h, true
	}
	// If it already has PNG magic but invalid/truncated header, don't retry DecodeConfig.
	if n >= 8 && string(hdr[:8]) == pngSignature {
		return 0, 0, false
	}
	mr := io.MultiReader(bytes.NewReader(hdr[:n]), io.LimitReader(rc, (64<<10)-int64(n)))
	cfg, _, err := image.DecodeConfig(mr)
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxIconDim || cfg.Height > maxIconDim {
		return 0, 0, false
	}
	return cfg.Width, cfg.Height, true
}

func peekZipPNGDims(f *zip.File) (int, int, bool) {
	if f == nil || f.UncompressedSize64 < 24 || f.UncompressedSize64 > maxArchiveMemberBytes {
		return 0, 0, false
	}
	rc, err := f.Open()
	if err != nil {
		return 0, 0, false
	}
	defer rc.Close()
	var hdr [64]byte
	n, err := io.ReadFull(rc, hdr[:])
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return 0, 0, false
	}
	return peekPNGDims(hdr[:n])
}

func bestSquareIconCandidate(files []*zip.File, re *regexp.Regexp, skipNinePatch bool) *zip.File {
	const maxSquareIconProbes = 64
	var cands []*zip.File
	for _, f := range files {
		name := strings.ToLower(f.Name)
		if !re.MatchString(name) || (skipNinePatch && strings.HasSuffix(name, ".9.png")) || f.UncompressedSize64 < 24 || f.UncompressedSize64 > maxArchiveMemberBytes {
			continue
		}
		cands = append(cands, f)
	}
	if len(cands) == 0 {
		return nil
	}
	// Largest files first so modern aapt2 --shorten-resource-paths APKs with
	// 500-2,000 tiny res/*.png assets find the launcher icon in the top few probes.
	slices.SortStableFunc(cands, func(a, b *zip.File) int {
		if b.UncompressedSize64 > a.UncompressedSize64 {
			return 1
		}
		if b.UncompressedSize64 < a.UncompressedSize64 {
			return -1
		}
		return 0
	})
	limit := min(len(cands), maxSquareIconProbes)
	bestScore := -1.0
	var best *zip.File
	for _, f := range cands[:limit] {
		w, h, ok := peekZipImageDims(f)
		if !ok || w < 96 || h < 96 {
			continue
		}
		score := float64(min(w, h))/float64(max(w, h))*0.7 + (1.0-math.Min(1.0, math.Abs(float64(max(w, h)-512))/512.0))*0.3
		if score > bestScore {
			bestScore, best = score, f
			if bestScore >= 0.99 {
				break
			}
		}
	}
	return best
}

func extractAPKIconHeuristicFromReader(zr *zip.Reader, idx map[string]*zip.File, table *apkparser.ResourceTable) string {
	var bestLauncher, bestAny *zip.File
	for _, f := range zr.File {
		low := strings.ToLower(f.Name)
		if reAPKLauncherIcon.MatchString(low) && (bestLauncher == nil || f.UncompressedSize64 > bestLauncher.UncompressedSize64) {
			bestLauncher = f
		} else if bestLauncher == nil && reAPKAnyResImg.MatchString(low) && (bestAny == nil || f.UncompressedSize64 > bestAny.UncompressedSize64) {
			bestAny = f
		}
	}
	if best := bestLauncher; best != nil {
		return imageToBase64(readZipLimited(best, maxArchiveMemberBytes))
	}
	if bestAny != nil {
		return imageToBase64(readZipLimited(bestAny, maxArchiveMemberBytes))
	}
	for _, f := range zr.File {
		low := strings.ToLower(f.Name)
		if reAPKAdaptiveXML.MatchString(low) && bytes.Contains(apkXML(f, table), []byte("<adaptive-icon")) {
			if s := extractAPKIconFromAdaptiveXML(zr, idx, table, strings.TrimSuffix(filepath.Base(low), filepath.Ext(low))); s != "" {
				return s
			}
		}
		if reAPKLauncherVec.MatchString(low) {
			if data := apkXML(f, table); bytes.Contains(data, []byte("<vector")) {
				if img := renderVectorDrawableToImage(data, maxProductIconDim); img != nil {
					return encodePNGDataURL(img)
				}
			}
		}
	}
	if f := bestSquareIconCandidate(zr.File, reAPKRootImg, true); f != nil {
		return imageToBase64(readZipLimited(f, maxArchiveMemberBytes))
	}
	if f := bestSquareIconCandidate(zr.File, reAPKAssetImg, false); f != nil {
		return imageToBase64(readZipLimited(f, maxArchiveMemberBytes))
	}
	return ""
}

func parseIPAFromPath(path, origFilename string, fileSize int64) (gin.H, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read IPA: %w", err)
	}
	defer zr.Close()
	return parseIPAFromZip(&zr.Reader, origFilename, fileSize)
}

type ipaIconGroup struct {
	Primary struct {
		Name  string   `plist:"CFBundleIconName"`
		Files []string `plist:"CFBundleIconFiles"`
	} `plist:"CFBundlePrimaryIcon"`
}

type ipaInfoPlist struct {
	BundleID    string       `plist:"CFBundleIdentifier"`
	Version     string       `plist:"CFBundleShortVersionString"`
	Build       string       `plist:"CFBundleVersion"`
	DisplayName string       `plist:"CFBundleDisplayName"`
	Name        string       `plist:"CFBundleName"`
	MinOS       string       `plist:"MinimumOSVersion"`
	IconName    string       `plist:"CFBundleIconName"`
	Icons       ipaIconGroup `plist:"CFBundleIcons"`
	IconsIPad   ipaIconGroup `plist:"CFBundleIcons~ipad"`
}

func parseIPAFromZip(zr *zip.Reader, origFilename string, fileSize int64) (gin.H, error) {
	idx := indexZipFiles(zr.File)
	var plistFile *zip.File
	var appDir string
	for _, f := range zr.File {
		if strings.HasPrefix(f.Name, "Payload/") && strings.HasSuffix(f.Name, ".app/Info.plist") && strings.Count(f.Name, "/") == 2 {
			plistFile, appDir = f, filepath.Dir(f.Name)
			break
		}
	}
	if plistFile == nil {
		return nil, fmt.Errorf("Info.plist not found")
	}
	plistData := readZipLimited(plistFile, maxArchiveMemberBytes)
	if plistData == nil {
		return nil, fmt.Errorf("Info.plist too large or unreadable")
	}
	var info ipaInfoPlist
	if _, err := plist.Unmarshal(plistData, &info); err != nil {
		return nil, fmt.Errorf("failed to parse Info.plist: %w", err)
	}
	res := gin.H{
		"platform": "ios", "bundle_id": info.BundleID, "version": info.Version, "build": info.Build,
		"app_name": coalesceFirstNonEmpty(info.DisplayName, info.Name), "min_os": "iOS " + info.MinOS,
		"file_size": fileSize, "file_name": origFilename,
	}
	icon := extractIPAIconFromAssetsCar(idx, appDir, info)
	if icon == "" {
		icon = extractIPAIcon(zr, idx, appDir, info)
	}
	if icon != "" {
		res["icon_base64"] = icon
	}
	if prof := parseMobileProvisionRaw(readZipLimited(idx[appDir+"/embedded.mobileprovision"], maxArchiveMemberBytes)); prof != nil {
		res["provisioning_profile"] = prof.toGinH()
	}
	return res, nil
}

func strFromMap(m map[string]any, key string) string { s, _ := m[key].(string); return s }

func extractAPKIconFromAdaptiveXML(zr *zip.Reader, idx map[string]*zip.File, table *apkparser.ResourceTable, base string) string {
	var xmlData []byte
	for _, d := range []string{"mipmap-anydpi-v26", "drawable-anydpi-v26", "mipmap-anydpi", "drawable-anydpi"} {
		if xmlData = apkXML(idx["res/"+d+"/"+base+".xml"], table); len(xmlData) > 0 {
			break
		}
	}
	if img := adaptiveIconImage(zr, idx, table, xmlData, maxProductIconDim, 0); img != nil {
		return encodePNGDataURL(img)
	}
	return ""
}

// adaptiveIconImage composites an <adaptive-icon>'s background and foreground
// and crops to the 72x72dp middle of the 108x108dp layers that launchers show.
func adaptiveIconImage(zr *zip.Reader, idx map[string]*zip.File, table *apkparser.ResourceTable, xmlData []byte, outSize, depth int) image.Image {
	var ai struct {
		Background struct {
			Drawable string `xml:"drawable,attr"`
		} `xml:"background"`
		Foreground struct {
			Drawable string `xml:"drawable,attr"`
		} `xml:"foreground"`
	}
	if len(xmlData) == 0 || xml.Unmarshal(xmlData, &ai) != nil {
		return nil
	}
	bgVal, bgRef := strings.TrimSpace(ai.Background.Drawable), ""
	var bgFill *image.Uniform
	if hexCol, a := parseAndroidColor(bgVal); len(hexCol) != 7 {
		bgRef = bgVal
	} else {
		r, _ := strconv.ParseUint(hexCol[1:3], 16, 8)
		g, _ := strconv.ParseUint(hexCol[3:5], 16, 8)
		b, _ := strconv.ParseUint(hexCol[5:7], 16, 8)
		bgFill = &image.Uniform{C: color.NRGBA{R: uint8(r), G: uint8(g), B: uint8(b), A: uint8(a*255 + 0.5)}}
	}
	full := outSize * 3 / 2
	bgImg, fgImg := loadDrawableImage(zr, idx, table, bgRef, full, depth), loadDrawableImage(zr, idx, table, ai.Foreground.Drawable, full, depth)
	if fgImg == nil && bgImg == nil && bgFill == nil {
		return nil
	}
	canvas := image.NewRGBA(image.Rect(0, 0, full, full))
	if bgFill != nil {
		draw.Draw(canvas, canvas.Bounds(), bgFill, image.Point{}, draw.Src)
	}
	for _, img := range []image.Image{bgImg, fgImg} {
		if img != nil {
			draw.Draw(canvas, canvas.Bounds(), scaleImageToFit(img, full), image.Point{}, draw.Over)
		}
	}
	m := (full - outSize) / 2
	return canvas.SubImage(image.Rect(m, m, m+outSize, m+outSize))
}

// loadDrawableImage loads a drawable by reference (@mipmap/name) or by the
// res/ path compiled XML resolves it to.
func loadDrawableImage(zr *zip.Reader, idx map[string]*zip.File, table *apkparser.ResourceTable, ref string, size, depth int) image.Image {
	base := normResBase(ref)
	if depth > 2 || base == "" {
		return nil
	}
	var xmls []*zip.File
	if strings.HasPrefix(ref, "res/") {
		var f *zip.File
		if idx != nil {
			f = idx[ref]
		} else {
			for _, cand := range zr.File {
				if cand.Name == ref {
					f = cand
					break
				}
			}
		}
		if f != nil {
			if !strings.HasSuffix(strings.ToLower(ref), ".xml") {
				return decodeDrawable(readZipLimited(f, maxArchiveMemberBytes), size)
			}
			xmls = append(xmls, f)
		}
	} else {
		if img := decodeDrawable(readZipLimited(findBestAPKResImg(zr, base), maxArchiveMemberBytes), size); img != nil {
			return img
		}
		for _, f := range zr.File {
			if low := strings.ToLower(f.Name); (strings.HasPrefix(low, "res/mipmap") || strings.HasPrefix(low, "res/drawable")) && strings.HasSuffix(low, "/"+base+".xml") {
				xmls = append(xmls, f)
			}
		}
	}
	for _, f := range xmls {
		data := apkXML(f, table)
		if bytes.Contains(data, []byte("<adaptive-icon")) {
			if img := adaptiveIconImage(zr, idx, table, data, size, depth+1); img != nil {
				return img
			}
		}
		if bytes.Contains(data, []byte("<vector")) {
			if img := renderVectorDrawableToImage(data, size); img != nil {
				return img
			}
		}
		for dec := xml.NewDecoder(bytes.NewReader(data)); ; {
			tok, err := dec.Token()
			if err != nil {
				break
			}
			if t, ok := tok.(xml.StartElement); ok {
				for _, a := range t.Attr {
					if (a.Name.Local == "src" || a.Name.Local == "drawable") && (strings.HasPrefix(a.Value, "@") || strings.HasPrefix(a.Value, "res/")) {
						if img := loadDrawableImage(zr, idx, table, a.Value, size, depth+1); img != nil {
							return img
						}
					}
				}
			}
		}
	}
	return nil
}

func decodeDrawable(b []byte, size int) image.Image {
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(b)); err == nil && cfg.Width <= maxIconDim && cfg.Height <= maxIconDim {
		if img, _, err := image.Decode(bytes.NewReader(b)); err == nil {
			return scaleImageToFit(img, size)
		}
	}
	return nil
}

func renderVectorDrawableToImage(xmlData []byte, size int) image.Image {
	svg, ok := vectorDrawableToSVG(xmlData)
	if !ok {
		return nil
	}
	icon, err := oksvg.ReadIconStream(strings.NewReader(svg))
	if err != nil {
		return nil
	}
	icon.SetTarget(0, 0, float64(size), float64(size))
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	icon.Draw(rasterx.NewDasher(size, size, rasterx.NewScannerGV(size, size, img, img.Bounds())), 1.0)
	return img
}

func encodePNGDataURL(img image.Image) string {
	if img == nil {
		return ""
	}
	img, _, _, _ = downscaleImageToFit(img, maxProductIconDim)
	var out bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.DefaultCompression}
	if enc.Encode(&out, img) != nil {
		return ""
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(out.Bytes())
}

func scaleImageToFit(src image.Image, size int) image.Image {
	if src == nil || size <= 0 {
		return image.NewRGBA(image.Rect(0, 0, max(0, size), max(0, size)))
	}
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	if sw == 0 || sh == 0 {
		return image.NewRGBA(image.Rect(0, 0, size, size))
	}
	if sw == size && sh == size && sb.Min.X == 0 && sb.Min.Y == 0 {
		return src
	}
	dst := image.NewRGBA(image.Rect(0, 0, size, size))
	s := min(float64(size)/float64(sw), float64(size)/float64(sh))
	nw, nh := max(1, int(float64(sw)*s+0.5)), max(1, int(float64(sh)*s+0.5))
	offX, offY := (size-nw)/2, (size-nh)/2
	dstRect := image.Rect(offX, offY, offX+nw, offY+nh)
	if sw <= nw*2 && sh <= nh*2 {
		draw.ApproxBiLinear.Scale(dst, dstRect, src, sb, draw.Src, nil)
	} else {
		draw.BiLinear.Scale(dst, dstRect, src, sb, draw.Src, nil)
	}
	return dst
}

type vectorPathXML struct {
	D           string `xml:"pathData,attr"`
	Fill        string `xml:"fillColor,attr"`
	FillAlpha   string `xml:"fillAlpha,attr"`
	Stroke      string `xml:"strokeColor,attr"`
	StrokeW     string `xml:"strokeWidth,attr"`
	StrokeAlpha string `xml:"strokeAlpha,attr"`
	FillType    string `xml:"fillType,attr"`
}
type vectorGroupXML struct {
	Paths  []vectorPathXML  `xml:"path"`
	Groups []vectorGroupXML `xml:"group"`
}

func collectVectorPaths(dst *[]vectorPathXML, ps []vectorPathXML, gs []vectorGroupXML) {
	for _, p := range ps {
		if p.D != "" {
			*dst = append(*dst, p)
		}
	}
	for _, g := range gs {
		collectVectorPaths(dst, g.Paths, g.Groups)
	}
}

func vectorDrawableToSVG(xmlData []byte) (string, bool) {
	var v struct {
		ViewportW float64          `xml:"viewportWidth,attr"`
		ViewportH float64          `xml:"viewportHeight,attr"`
		Paths     []vectorPathXML  `xml:"path"`
		Groups    []vectorGroupXML `xml:"group"`
	}
	if xml.Unmarshal(xmlData, &v) != nil {
		return "", false
	}
	if v.ViewportW <= 0 {
		v.ViewportW = 24
	}
	if v.ViewportH <= 0 {
		v.ViewportH = 24
	}
	var paths []vectorPathXML
	collectVectorPaths(&paths, v.Paths, v.Groups)
	if len(paths) == 0 {
		return "", false
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %g %g">`, v.ViewportW, v.ViewportH)
	for _, p := range paths {
		fill, fa := parseAndroidColor(p.Fill)
		if f, err := strconv.ParseFloat(p.FillAlpha, 64); err == nil {
			fa *= f
		}
		stroke, sa := parseAndroidColor(p.Stroke)
		if f, err := strconv.ParseFloat(p.StrokeAlpha, 64); err == nil {
			sa *= f
		}
		fmt.Fprintf(&b, `<path d="%s" fill="%s"`, xmlEscapeText(p.D), coalesceFirstNonEmpty(fill, "#000"))
		if fill != "" && fa < 1 {
			fmt.Fprintf(&b, ` fill-opacity="%0.3f"`, fa)
		}
		if stroke != "" {
			fmt.Fprintf(&b, ` stroke="%s"`, stroke)
		}
		if p.StrokeW != "" {
			fmt.Fprintf(&b, ` stroke-width="%s"`, xmlEscapeText(p.StrokeW))
		}
		if sa < 1 {
			fmt.Fprintf(&b, ` stroke-opacity="%0.3f"`, sa)
		}
		if strings.EqualFold(p.FillType, "evenOdd") || p.FillType == "1" {
			b.WriteString(` fill-rule="evenodd"`)
		}
		b.WriteString("/>")
	}
	b.WriteString("</svg>")
	return b.String(), true
}

// parseAndroidColor reads #RRGGBB, #AARRGGBB (or 0x...), or the signed
// decimal ARGB that compiled XML uses, as "#rrggbb" and an alpha in 0..1.
func parseAndroidColor(s string) (string, float64) {
	s = strings.ToLower(strings.TrimSpace(s))
	hex := strings.TrimPrefix(strings.TrimPrefix(s, "#"), "0x")
	var v uint64
	if hex != s && (len(hex) == 6 || len(hex) == 8) {
		n, err := strconv.ParseUint(hex, 16, 32)
		if err != nil {
			return "", 1
		}
		if v = n; len(hex) == 6 {
			v |= 0xff000000
		}
	} else if n, err := strconv.ParseInt(s, 10, 64); err == nil && hex == s {
		v = uint64(uint32(n))
	} else {
		return "", 1
	}
	return fmt.Sprintf("#%06x", v&0xffffff), float64(v>>24) / 255.0
}

func extractIPAIcon(zr *zip.Reader, idx map[string]*zip.File, appDir string, info ipaInfoPlist) string {
	var bases []string
	bases = append(bases, info.Icons.Primary.Files...)
	bases = append(bases, info.IconsIPad.Primary.Files...)

	var names []string
	suffixes := []string{"@3x~ipad.png", "@2x~ipad.png", "@3x.png", "@2x.png", "@3x~iphone.png", "@2x~iphone.png", "~ipad.png", "~iphone.png", ".png"}
	for _, n := range bases {
		n = strings.TrimSuffix(strings.TrimSpace(n), ".png")
		if n == "" {
			continue
		}
		for _, suf := range suffixes {
			names = append(names, n+suf)
		}
	}
	names = append(names,
		"AppIcon83.5x83.5@2x~ipad.png",
		"AppIcon76x76@2x~ipad.png",
		"AppIcon76x76@2x.png",
		"AppIcon60x60@3x.png",
		"AppIcon60x60@2x.png",
	)

	seen := map[string]struct{}{}
	var cands []*zip.File
	addFile := func(f *zip.File) {
		if f == nil {
			return
		}
		if _, ok := seen[f.Name]; ok {
			return
		}
		seen[f.Name] = struct{}{}
		cands = append(cands, f)
	}
	for _, n := range names {
		addFile(idx[appDir+"/"+n])
	}
	for _, f := range zr.File {
		if strings.HasPrefix(f.Name, appDir+"/") && strings.Count(strings.TrimPrefix(f.Name, appDir+"/"), "/") == 0 && strings.HasSuffix(strings.ToLower(f.Name), ".png") {
			if low := strings.ToLower(filepath.Base(f.Name)); strings.Contains(low, "appicon") || strings.HasPrefix(low, "icon") {
				addFile(f)
			}
		}
	}

	type ipaIconCand struct {
		f    *zip.File
		area int
	}
	ranked := make([]ipaIconCand, 0, len(cands))
	for _, f := range cands {
		area := 0
		if w, h, ok := peekZipPNGDims(f); ok {
			area = w * h
		}
		ranked = append(ranked, ipaIconCand{f: f, area: area})
	}
	slices.SortStableFunc(ranked, func(a, b ipaIconCand) int {
		return b.area - a.area
	})
	for _, c := range ranked {
		raw := readZipLimited(c.f, maxArchiveMemberBytes)
		if len(raw) == 0 {
			continue
		}
		if url, _ := decodeIconDataURLWithArea(raw); url != "" {
			return url
		}
	}
	return ""
}

func decodeIconDataURLWithArea(b []byte) (string, int) {
	if len(b) == 0 {
		return "", 0
	}
	if isCgBI(b) {
		img := decodeCgBI(b)
		if img == nil {
			return "", 0
		}
		sz := img.Bounds().Size()
		if sz.X <= 0 || sz.Y <= 0 || sz.X > maxIconDim || sz.Y > maxIconDim {
			return "", 0
		}
		return encodePNGDataURL(img), sz.X * sz.Y
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxIconDim || cfg.Height > maxIconDim {
		return "", 0
	}
	img, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		return "", 0
	}
	area := cfg.Width * cfg.Height
	if format == "png" && cfg.Width <= maxProductIconDim && cfg.Height <= maxProductIconDim {
		return "data:image/png;base64," + base64.StdEncoding.EncodeToString(b), area
	}
	return encodePNGDataURL(img), area
}

func ipaIconCandidateNames(info ipaInfoPlist) []string {
	cands := []string{info.IconName, info.Icons.Primary.Name, info.IconsIPad.Primary.Name}
	for _, s := range append(append([]string(nil), info.Icons.Primary.Files...), info.IconsIPad.Primary.Files...) {
		s = strings.TrimSuffix(s, ".png")
		s = strings.TrimSuffix(s, "~ipad")
		s = strings.TrimSuffix(s, "~iphone")
		s = strings.TrimSuffix(s, "@2x")
		s = strings.TrimSuffix(s, "@3x")
		cands = append(cands, s)
	}
	cands = append(cands, "AppIcon", "App-Icon", "AppIcon60x60", "AppIcon76x76", "AppIcon83.5x83.5")
	seen := map[string]struct{}{}
	out := make([]string, 0, len(cands))
	for _, name := range cands {
		if name = strings.TrimSpace(name); name != "" {
			if _, ok := seen[name]; !ok {
				seen[name] = struct{}{}
				out = append(out, name)
			}
		}
	}
	return out
}

func extractIPAIconFromAssetsCar(idx map[string]*zip.File, appDir string, info ipaInfoPlist) string {
	data := readZipLimited(idx[appDir+"/Assets.car"], maxArchiveMemberBytes)
	if len(data) == 0 {
		return ""
	}
	names := ipaIconCandidateNames(info)
	if img := decodeAssetsCarHighResIcon(data, names); img != nil {
		return encodePNGDataURL(img)
	}
	return ""
}

// bomArchive is a zero-copy reader over an Apple BOMStore (Assets.car).
// It resolves block indices directly against the backing slice and follows
// leaf tree.Forward links across all B-Tree leaves with cycle guards.
type bomArchive struct {
	data          []byte
	indexOffset   uint32
	numBlocks     uint32
	keyFormatIdx  uint32
	facetKeysIdx  uint32
	renditionsIdx uint32
}

func parseBOMArchive(data []byte) (bomArchive, bool) {
	if len(data) < 512 || string(data[0:8]) != "BOMStore" {
		return bomArchive{}, false
	}
	indexOffset := binary.BigEndian.Uint32(data[16:20])
	varsOffset := binary.BigEndian.Uint32(data[24:28])
	if uint64(indexOffset)+4 > uint64(len(data)) || uint64(varsOffset)+4 > uint64(len(data)) {
		return bomArchive{}, false
	}
	numBlocks := binary.BigEndian.Uint32(data[indexOffset : indexOffset+4])
	if numBlocks == 0 || uint64(indexOffset)+4+uint64(numBlocks)*8 > uint64(len(data)) {
		return bomArchive{}, false
	}
	// Block 0 must be null (address=0, length=0).
	if binary.BigEndian.Uint32(data[indexOffset+4:indexOffset+8]) != 0 ||
		binary.BigEndian.Uint32(data[indexOffset+8:indexOffset+12]) != 0 {
		return bomArchive{}, false
	}

	arc := bomArchive{
		data:        data,
		indexOffset: indexOffset,
		numBlocks:   numBlocks,
	}

	varsCount := binary.BigEndian.Uint32(data[varsOffset : varsOffset+4])
	pos := int(varsOffset) + 4
	for i := uint32(0); i < varsCount; i++ {
		if pos+5 > len(data) {
			return bomArchive{}, false
		}
		blkIdx := binary.BigEndian.Uint32(data[pos : pos+4])
		nameLen := int(data[pos+4])
		pos += 5
		if pos+nameLen > len(data) {
			return bomArchive{}, false
		}
		switch string(data[pos : pos+nameLen]) {
		case "KEYFORMAT":
			arc.keyFormatIdx = blkIdx
		case "FACETKEYS":
			arc.facetKeysIdx = blkIdx
		case "RENDITIONS":
			arc.renditionsIdx = blkIdx
		}
		pos += nameLen
	}
	return arc, true
}

func (b *bomArchive) block(index uint32) ([]byte, bool) {
	if index >= b.numBlocks {
		return nil, false
	}
	off := int(b.indexOffset) + 4 + int(index)*8
	addr := binary.BigEndian.Uint32(b.data[off : off+4])
	length := binary.BigEndian.Uint32(b.data[off+4 : off+8])
	if uint64(addr)+uint64(length) > uint64(len(b.data)) {
		return nil, false
	}
	return b.data[addr : addr+length], true
}

func (b *bomArchive) walkTree(treeIdx uint32, fn func(key, val []byte) bool) bool {
	entry, ok := b.block(treeIdx)
	if !ok || len(entry) < 21 || string(entry[0:4]) != "tree" {
		return false
	}
	nodeIdx := binary.BigEndian.Uint32(entry[8:12])

	// Descend internal branch nodes to the leftmost leaf with cycle guard.
	const maxTreeDepth = 64
	var visitedBranch [maxTreeDepth]uint32
	depth := 0
	for {
		node, ok := b.block(nodeIdx)
		if !ok || len(node) < 12 {
			return false
		}
		isLeaf := binary.BigEndian.Uint16(node[0:2])
		count := int(binary.BigEndian.Uint16(node[2:4]))
		if isLeaf != 0 {
			break
		}
		if count == 0 || len(node) < 20 || depth >= maxTreeDepth {
			return false
		}
		for i := 0; i < depth; i++ {
			if visitedBranch[i] == nodeIdx {
				return false
			}
		}
		visitedBranch[depth] = nodeIdx
		depth++
		nodeIdx = binary.BigEndian.Uint32(node[12:16])
	}

	// Follow tree.Forward across all leaves with cycle guard.
	var smallVisited [32]uint32
	smallLen := 0
	var largeVisited map[uint32]struct{}
	maxLeaves := int(b.numBlocks)
	for steps := 0; nodeIdx != 0 && steps < maxLeaves; steps++ {
		if largeVisited != nil {
			if _, seen := largeVisited[nodeIdx]; seen {
				break
			}
			largeVisited[nodeIdx] = struct{}{}
		} else {
			dup := false
			for i := 0; i < smallLen; i++ {
				if smallVisited[i] == nodeIdx {
					dup = true
					break
				}
			}
			if dup {
				break
			}
			if smallLen < len(smallVisited) {
				smallVisited[smallLen] = nodeIdx
				smallLen++
			} else {
				largeVisited = make(map[uint32]struct{}, 64)
				for _, id := range smallVisited {
					largeVisited[id] = struct{}{}
				}
				largeVisited[nodeIdx] = struct{}{}
			}
		}

		node, ok := b.block(nodeIdx)
		if !ok || len(node) < 12 {
			break
		}
		isLeaf := binary.BigEndian.Uint16(node[0:2])
		count := int(binary.BigEndian.Uint16(node[2:4]))
		forward := binary.BigEndian.Uint32(node[4:8])
		if isLeaf == 0 || 12+count*8 > len(node) {
			break
		}
		for i := 0; i < count; i++ {
			off := 12 + i*8
			valIdx := binary.BigEndian.Uint32(node[off : off+4])
			keyIdx := binary.BigEndian.Uint32(node[off+4 : off+8])
			kBytes, okK := b.block(keyIdx)
			vBytes, okV := b.block(valIdx)
			if !okK || !okV {
				continue
			}
			if !fn(kBytes, vBytes) {
				return true
			}
		}
		nodeIdx = forward
	}
	return true
}

func matchASCIIStem(rawName []byte, candidates []string) bool {
	// Trim trailing NULs without allocating.
	end := len(rawName)
	for end > 0 && rawName[end-1] == 0 {
		end--
	}
	rawName = rawName[:end]
	// Strip extension (last '.' after any '/').
	for i := len(rawName) - 1; i >= 0; i-- {
		if rawName[i] == '/' || rawName[i] == '\\' {
			break
		}
		if rawName[i] == '.' {
			rawName = rawName[:i]
			break
		}
	}
	if len(rawName) == 0 {
		return false
	}
	for _, c := range candidates {
		if len(c) != len(rawName) {
			continue
		}
		eq := true
		for i := 0; i < len(rawName); i++ {
			a, b := rawName[i], c[i]
			if a >= 'A' && a <= 'Z' {
				a += 'a' - 'A'
			}
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if a != b {
				eq = false
				break
			}
		}
		if eq {
			return true
		}
	}
	return false
}

// decodeAssetsCarHighResIcon parses Assets.car RENDITIONS directly with a
// zero-copy BOM/B-Tree scanner (following tree.Forward across all leaves),
// peeking only the 184-byte CSI header during the scan and running CELM/LZFSE
// decoding once on only the winning highest-resolution rendition.
func decodeAssetsCarHighResIcon(data []byte, candidateNames []string) image.Image {
	arc, ok := parseBOMArchive(data)
	if !ok || arc.keyFormatIdx == 0 || arc.facetKeysIdx == 0 || arc.renditionsIdx == 0 {
		return nil
	}
	kf, ok := arc.block(arc.keyFormatIdx)
	if !ok || len(kf) < 12 {
		return nil
	}
	tokenCount := int(binary.LittleEndian.Uint32(kf[8:12]))
	if tokenCount < 0 || 12+tokenCount*4 > len(kf) {
		return nil
	}
	const attrIdentifier = uint32(17)
	identIdx := -1
	for i := 0; i < tokenCount; i++ {
		if binary.LittleEndian.Uint32(kf[12+i*4:16+i*4]) == attrIdentifier {
			identIdx = i
			break
		}
	}

	var wantIDsBuf [8]uint16
	wantIDs := wantIDsBuf[:0]
	addWantID := func(id uint16) {
		for _, v := range wantIDs {
			if v == id {
				return
			}
		}
		wantIDs = append(wantIDs, id)
	}
	hasWantID := func(id uint16) bool {
		for _, v := range wantIDs {
			if v == id {
				return true
			}
		}
		return false
	}

	arc.walkTree(arc.facetKeysIdx, func(k, v []byte) bool {
		matched := false
		for _, name := range candidateNames {
			if len(k) == len(name) && string(k) == name {
				matched = true
				break
			}
		}
		if !matched || len(v) < 6 {
			return true
		}
		numAttrs := int(binary.LittleEndian.Uint16(v[4:6]))
		if 6+numAttrs*4 > len(v) {
			return true
		}
		for i := 0; i < numAttrs; i++ {
			off := 6 + i*4
			if binary.LittleEndian.Uint16(v[off:off+2]) == uint16(attrIdentifier) {
				addWantID(binary.LittleEndian.Uint16(v[off+2 : off+4]))
			}
		}
		return true
	})

	type carIconCand struct {
		val    []byte
		w, h   int
		area   int
		square bool
		isBGRA bool
	}
	var candsBuf [16]carIconCand
	cands := candsBuf[:0]

	arc.walkTree(arc.renditionsIdx, func(k, v []byte) bool {
		if len(k) < tokenCount*2 || len(v) < 184 || string(v[0:4]) != "ISTC" {
			return true
		}
		pixFmt := string(v[24:28])
		isBGRA := pixFmt == "BGRA"
		if !isBGRA && pixFmt != " 8AG" {
			return true
		}
		w := int(binary.LittleEndian.Uint32(v[12:16]))
		h := int(binary.LittleEndian.Uint32(v[16:20]))
		if w <= 0 || h <= 0 || w > maxIconDim || h > maxIconDim {
			return true
		}
		idMatch := false
		if identIdx >= 0 {
			ident := binary.LittleEndian.Uint16(k[identIdx*2 : identIdx*2+2])
			idMatch = hasWantID(ident)
		}
		if !idMatch && !matchASCIIStem(v[40:168], candidateNames) {
			return true
		}
		square := w == h
		if !square && !idMatch {
			return true
		}
		tvlLen := int(binary.LittleEndian.Uint32(v[168:172]))
		celmOff := 184 + tvlLen
		if celmOff < 184 || celmOff+16 > len(v) || string(v[celmOff:celmOff+4]) != "MLEC" {
			return true
		}
		ver := binary.LittleEndian.Uint32(v[celmOff+4 : celmOff+8])
		comp := binary.LittleEndian.Uint32(v[celmOff+8 : celmOff+12])
		if ver > 3 || (comp != 0 && comp != 2 && comp != 4) {
			return true
		}
		cands = append(cands, carIconCand{
			val:    v,
			w:      w,
			h:      h,
			area:   w * h,
			square: square,
			isBGRA: isBGRA,
		})
		return true
	})

	if len(cands) == 0 {
		return nil
	}
	slices.SortStableFunc(cands, func(a, b carIconCand) int {
		if a.square != b.square {
			if a.square {
				return -1
			}
			return 1
		}
		if a.isBGRA != b.isBGRA {
			if a.isBGRA {
				return -1
			}
			return 1
		}
		return b.area - a.area
	})
	for _, c := range cands {
		if img := decodeAssetsCarRendition(c.val, c.w, c.h, c.isBGRA); img != nil {
			return img
		}
	}
	return nil
}

func decodeAssetsCarRendition(all []byte, w, h int, isBGRA bool) image.Image {
	tvlLen := int(binary.LittleEndian.Uint32(all[168:172]))
	celmOff := 184 + tvlLen
	if celmOff < 184 || celmOff+16 > len(all) || string(all[celmOff:celmOff+4]) != "MLEC" {
		return nil
	}
	ver := binary.LittleEndian.Uint32(all[celmOff+4 : celmOff+8])
	comp := binary.LittleEndian.Uint32(all[celmOff+8 : celmOff+12])
	rawLen := binary.LittleEndian.Uint32(all[celmOff+12 : celmOff+16])
	payload := all[celmOff+16:]

	pix := decodeCELMPixels(ver, comp, rawLen, payload, w, h)
	opaque := (binary.LittleEndian.Uint32(all[8:12]) & (1 << 3)) != 0
	if !isBGRA {
		if len(pix) < w*h*2 {
			return nil
		}
		stride := w * 2
		if extra := len(pix) - w*h*2; extra > 0 && extra%h == 0 && (extra/h)%2 == 0 {
			stride = w*2 + extra/h
		}
		img := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			srcRow := pix[y*stride : y*stride+w*2]
			dstRow := img.Pix[y*img.Stride : y*img.Stride+w*4]
			for sx, dx := 0, 0; sx < w*2; sx, dx = sx+2, dx+4 {
				g, a := srcRow[sx], srcRow[sx+1]
				if opaque {
					a = 255
				} else if a > 0 && a < 255 {
					g = uint8(min(255, int(g)*255/int(a)))
				}
				dstRow[dx], dstRow[dx+1], dstRow[dx+2], dstRow[dx+3] = g, g, g, a
			}
		}
		return img
	}

	if len(pix) < w*h*4 {
		return nil
	}
	stride := w * 4
	if extra := len(pix) - w*h*4; extra > 0 && extra%h == 0 && (extra/h)%4 == 0 {
		stride = w*4 + extra/h
	}
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		srcRow := pix[y*stride : y*stride+w*4]
		dstRow := img.Pix[y*img.Stride : y*img.Stride+w*4]
		for x := 0; x < w*4; x += 4 {
			b, g, r, a := srcRow[x], srcRow[x+1], srcRow[x+2], srcRow[x+3]
			if opaque {
				a = 255
			} else if a > 0 && a < 255 {
				r = uint8(min(255, int(r)*255/int(a)))
				g = uint8(min(255, int(g)*255/int(a)))
				b = uint8(min(255, int(b)*255/int(a)))
			}
			dstRow[x], dstRow[x+1], dstRow[x+2], dstRow[x+3] = r, g, b, a
		}
	}
	return img
}

func appendCELMChunk(dst *bytes.Buffer, comp uint32, src []byte, maxBytes int64) bool {
	switch comp {
	case 0: // uncompressed
		if int64(dst.Len())+int64(len(src)) > maxBytes {
			return false
		}
		dst.Write(src)
		return true
	case 2: // gzip
		zr, err := gzip.NewReader(bytes.NewReader(src))
		if err != nil {
			return false
		}
		defer zr.Close()
		remain := maxBytes - int64(dst.Len())
		n, err := io.Copy(dst, io.LimitReader(zr, remain+1))
		return err == nil && n <= remain
	case 4: // lzfse
		out := lzfse.DecodeBuffer(src)
		if len(out) == 0 || int64(dst.Len())+int64(len(out)) > maxBytes {
			return false
		}
		dst.Write(out)
		return true
	default:
		return false
	}
}

func decodeCELMPixels(ver, comp, rawLen uint32, payload []byte, w, h int) []byte {
	const maxRaw = 32 << 20
	switch ver {
	case 0, 2:
		if int(rawLen) <= 0 || int(rawLen) > len(payload) {
			return nil
		}
		if comp == 0 {
			return payload[:rawLen]
		}
		if comp == 4 {
			out := lzfse.DecodeBuffer(payload[:rawLen])
			if len(out) == 0 {
				return nil
			}
			return out
		}
		var out bytes.Buffer
		out.Grow(w * h * 4)
		if !appendCELMChunk(&out, comp, payload[:rawLen], maxRaw) {
			return nil
		}
		return out.Bytes()
	case 1, 3:
		if rawLen == 0 || rawLen > uint32(h) {
			return nil
		}
		var out bytes.Buffer
		out.Grow(w * h * 4)
		off := 0
		for i := uint32(0); i < rawLen; i++ {
			if off+20 > len(payload) || string(payload[off:off+4]) != "KCBC" {
				return nil
			}
			chunkLen := int(binary.LittleEndian.Uint32(payload[off+16 : off+20]))
			off += 20
			if chunkLen <= 0 || off+chunkLen > len(payload) {
				return nil
			}
			if !appendCELMChunk(&out, comp, payload[off:off+chunkLen], maxRaw) {
				return nil
			}
			off += chunkLen
		}
		return out.Bytes()
	default:
		return nil
	}
}

// imageToBase64 returns b as a PNG data URL, or "" when it does not decode:
// a browser could not show it either. PNGs are kept as is; Apple's CgBI PNGs
// and other formats are re-encoded.
func imageToBase64(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	if isCgBI(b) {
		if img := decodeCgBI(b); img != nil {
			return encodePNGDataURL(img)
		}
		return ""
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxIconDim || cfg.Height > maxIconDim {
		return ""
	}
	img, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		return ""
	}
	if format == "png" && cfg.Width <= maxProductIconDim && cfg.Height <= maxProductIconDim {
		return "data:image/png;base64," + base64.StdEncoding.EncodeToString(b)
	}
	return encodePNGDataURL(img)
}

const pngSignature = "\x89PNG\r\n\x1a\n"

// isCgBI reports whether b is an Xcode-optimized PNG, whose first chunk is CgBI.
func isCgBI(b []byte) bool {
	return len(b) > 16 && string(b[:8]) == pngSignature && string(b[12:16]) == "CgBI"
}

// sliceChunksReader implements io.Reader and io.ByteReader over a slice of
// byte slices without concatenating them or causing flate.NewReader to
// allocate a bufio.Reader wrapper.
type sliceChunksReader struct {
	chunks [][]byte
	idx    int
	off    int
}

func (r *sliceChunksReader) Read(p []byte) (int, error) {
	for r.idx < len(r.chunks) {
		c := r.chunks[r.idx]
		if r.off >= len(c) {
			r.idx++
			r.off = 0
			continue
		}
		n := copy(p, c[r.off:])
		r.off += n
		return n, nil
	}
	return 0, io.EOF
}

func (r *sliceChunksReader) ReadByte() (byte, error) {
	for r.idx < len(r.chunks) {
		c := r.chunks[r.idx]
		if r.off >= len(c) {
			r.idx++
			r.off = 0
			continue
		}
		b := c[r.off]
		r.off++
		return b, nil
	}
	return 0, io.EOF
}

func paethPredictor(a, b, c uint8) uint8 {
	pc := int(c)
	pa := int(b) - pc
	pb := int(a) - pc
	p := pa + pb
	if p < 0 {
		p = -p
	}
	if pa < 0 {
		pa = -pa
	}
	if pb < 0 {
		pb = -pb
	}
	if pa <= pb && pa <= p {
		return a
	}
	if pb <= p {
		return b
	}
	return c
}

// decodeCgBI decodes an Xcode-optimized PNG: raw deflate IDAT without a zlib
// header, with pixels stored as premultiplied BGRA (color type 6) or opaque
// BGR (color type 2). Standard 8-bit non-interlaced RGBA/RGB images are
// inflated, unfiltered, and channel-swapped directly in a single streaming
// pass; exotic bit depths, color types, or interlaced PNGs fall back to
// png.Decode with zlib.NoCompression.
func decodeCgBI(b []byte) image.Image {
	if len(b) <= len(pngSignature) || string(b[:8]) != pngSignature {
		return nil
	}
	var ihdr []byte
	var w, h int
	var hasTRNS bool
	var idatBuf [8][]byte
	idatChunks := idatBuf[:0]

	for p := len(pngSignature); p+12 <= len(b); {
		n := int(binary.BigEndian.Uint32(b[p:]))
		if n < 0 || n > len(b)-p-12 {
			return nil
		}
		typ, data := string(b[p+4:p+8]), b[p+8:p+8+n]
		p += 12 + n
		switch typ {
		case "CgBI":
		case "IHDR":
			if n < 13 {
				return nil
			}
			w = int(binary.BigEndian.Uint32(data[0:4]))
			h = int(binary.BigEndian.Uint32(data[4:8]))
			if w <= 0 || h <= 0 || w > maxIconDim || h > maxIconDim {
				return nil
			}
			ihdr = data
		case "tRNS":
			hasTRNS = true
		case "IDAT":
			idatChunks = append(idatChunks, data)
		case "IEND":
			if len(ihdr) < 13 || len(idatChunks) == 0 {
				return nil
			}
			bitDepth, colorType, compMethod, filterMethod, interlace := ihdr[8], ihdr[9], ihdr[10], ihdr[11], ihdr[12]
			if bitDepth == 8 && (colorType == 6 || colorType == 2) && compMethod == 0 && filterMethod == 0 && interlace == 0 && !hasTRNS {
				return decodeCgBIDirect(w, h, colorType, idatChunks)
			}
			return decodeCgBIFallback(b, w, h, idatChunks)
		}
	}
	return nil
}

func decodeCgBIDirect(w, h int, colorType byte, idatChunks [][]byte) image.Image {
	bpp := 4
	if colorType == 2 {
		bpp = 3
	}
	rowLen := w * bpp

	var src io.Reader
	if len(idatChunks) == 1 {
		src = bytes.NewReader(idatChunks[0])
	} else {
		src = &sliceChunksReader{chunks: idatChunks}
	}
	fr := flate.NewReader(src)
	defer fr.Close()

	rgba := image.NewRGBA(image.Rect(0, 0, w, h))
	prevBuf := make([]byte, 1+rowLen)
	curBuf := make([]byte, 1+rowLen)

	for y := 0; y < h; y++ {
		if _, err := io.ReadFull(fr, curBuf); err != nil {
			return nil
		}
		filter := curBuf[0]
		row := curBuf[1 : 1+rowLen]
		prev := prevBuf[1 : 1+rowLen]
		_ = row[rowLen-1]
		_ = prev[rowLen-1]

		switch filter {
		case 0: // None
		case 1: // Sub
			for i := bpp; i < rowLen; i++ {
				row[i] += row[i-bpp]
			}
		case 2: // Up
			for i := 0; i < rowLen; i++ {
				row[i] += prev[i]
			}
		case 3: // Average
			for i := 0; i < bpp; i++ {
				row[i] += prev[i] >> 1
			}
			for i := bpp; i < rowLen; i++ {
				row[i] += uint8((int(row[i-bpp]) + int(prev[i])) >> 1)
			}
		case 4: // Paeth
			for i := 0; i < bpp; i++ {
				row[i] += prev[i]
			}
			for i := bpp; i < rowLen; i++ {
				row[i] += paethPredictor(row[i-bpp], prev[i], prev[i-bpp])
			}
		default:
			return nil
		}

		dst := rgba.Pix[y*rgba.Stride : y*rgba.Stride+w*4]
		_ = dst[w*4-1]
		if colorType == 6 {
			for i := 0; i < rowLen; i += 4 {
				dst[i] = row[i+2]
				dst[i+1] = row[i+1]
				dst[i+2] = row[i]
				dst[i+3] = row[i+3]
			}
		} else {
			for sx, dx := 0, 0; sx < rowLen; sx, dx = sx+3, dx+4 {
				dst[dx] = row[sx+2]
				dst[dx+1] = row[sx+1]
				dst[dx+2] = row[sx]
				dst[dx+3] = 255
			}
		}
		prevBuf, curBuf = curBuf, prevBuf
	}

	var extra [1]byte
	if _, err := fr.Read(extra[:]); err != nil && err != io.EOF {
		return nil
	}
	return rgba
}

func decodeCgBIFallback(b []byte, w, h int, idatChunks [][]byte) image.Image {
	var out bytes.Buffer
	out.WriteString(pngSignature)
	chunk := func(typ string, data []byte) {
		var hdr [8]byte
		binary.BigEndian.PutUint32(hdr[:4], uint32(len(data)))
		copy(hdr[4:], typ)
		out.Write(hdr[:])
		out.Write(data)
		crc := crc32.NewIEEE()
		crc.Write(hdr[4:])
		crc.Write(data)
		out.Write(binary.BigEndian.AppendUint32(nil, crc.Sum32()))
	}
	limit := (int64(w)*8 + 1) * int64(h)
	for p := len(pngSignature); p+12 <= len(b); {
		n := int(binary.BigEndian.Uint32(b[p:]))
		if n < 0 || n > len(b)-p-12 {
			return nil
		}
		typ, data := string(b[p+4:p+8]), b[p+8:p+8+n]
		p += 12 + n
		switch typ {
		case "CgBI", "IDAT":
		case "IEND":
			var src io.Reader
			if len(idatChunks) == 1 {
				src = bytes.NewReader(idatChunks[0])
			} else {
				src = &sliceChunksReader{chunks: idatChunks}
			}
			fr := flate.NewReader(src)
			raw, err := io.ReadAll(io.LimitReader(fr, limit+1))
			_ = fr.Close()
			if err != nil || int64(len(raw)) > limit {
				return nil
			}
			var z bytes.Buffer
			zw, err := zlib.NewWriterLevel(&z, zlib.NoCompression)
			if err != nil {
				return nil
			}
			if _, err := zw.Write(raw); err != nil || zw.Close() != nil {
				return nil
			}
			chunk("IDAT", z.Bytes())
			chunk("IEND", nil)
			img, err := png.Decode(&out)
			if err != nil {
				return nil
			}
			switch m := img.(type) {
			case *image.NRGBA:
				rgba := image.NewRGBA(m.Rect)
				for i := 0; i+3 < len(m.Pix); i += 4 {
					rgba.Pix[i], rgba.Pix[i+1], rgba.Pix[i+2], rgba.Pix[i+3] = m.Pix[i+2], m.Pix[i+1], m.Pix[i], m.Pix[i+3]
				}
				return rgba
			case *image.RGBA:
				for i := 0; i+3 < len(m.Pix); i += 4 {
					m.Pix[i], m.Pix[i+2] = m.Pix[i+2], m.Pix[i]
				}
				return m
			}
			return nil
		default:
			chunk(typ, data)
		}
	}
	return nil
}

type parsedProvision struct {
	UUID, Name, AppIDName, AppIDPrefix, TeamID, TeamName, BundleID, Platform, ProfileType string
	ProvisionsAllDevices                                                                  bool
	CreationDate, ExpirationDate                                                          time.Time
	Entitlements                                                                          map[string]any
	ProvisionedDevices                                                                    []string
	Certificates                                                                          []CertificateInfo
}

type rawProvisionPlist struct {
	UUID                  string         `plist:"UUID"`
	Name                  string         `plist:"Name"`
	AppIDName             string         `plist:"AppIDName"`
	AppIDPrefix           []string       `plist:"ApplicationIdentifierPrefix"`
	TeamID                []string       `plist:"TeamIdentifier"`
	TeamName              string         `plist:"TeamName"`
	Platform              []string       `plist:"Platform"`
	ProvisionsAllDevices  bool           `plist:"ProvisionsAllDevices"`
	CreationDate          time.Time      `plist:"CreationDate"`
	ExpirationDate        time.Time      `plist:"ExpirationDate"`
	Entitlements          map[string]any `plist:"Entitlements"`
	ProvisionedDevices    []string       `plist:"ProvisionedDevices"`
	DeveloperCertificates [][]byte       `plist:"DeveloperCertificates"`
}

func parseMobileProvisionRaw(raw []byte) *parsedProvision {
	plistData := extractPlistFromCMS(raw)
	if plistData == nil {
		return nil
	}
	var r rawProvisionPlist
	if _, err := plist.Unmarshal(plistData, &r); err != nil {
		return nil
	}
	p := &parsedProvision{
		UUID: r.UUID, Name: r.Name, AppIDName: r.AppIDName, TeamName: r.TeamName,
		Platform: strings.Join(r.Platform, ", "), ProvisionsAllDevices: r.ProvisionsAllDevices,
		CreationDate: r.CreationDate, ExpirationDate: r.ExpirationDate, Entitlements: r.Entitlements,
		ProvisionedDevices: r.ProvisionedDevices,
		ProfileType:        determineProfileTypeTyped(r.ProvisionsAllDevices, r.Entitlements, len(r.ProvisionedDevices)),
	}
	if len(r.TeamID) > 0 {
		p.TeamID = r.TeamID[0]
	}
	if len(r.AppIDPrefix) > 0 {
		p.AppIDPrefix = r.AppIDPrefix[0]
	}
	if appID, ok := r.Entitlements["application-identifier"].(string); ok {
		_, p.BundleID, _ = strings.Cut(appID, ".")
	}
	for _, der := range r.DeveloperCertificates {
		if cert, err := x509.ParseCertificate(der); err == nil {
			p.Certificates = append(p.Certificates, CertificateInfo{
				Name: cert.Subject.CommonName, SerialNumber: cert.SerialNumber.Text(16),
				SHA1: fmt.Sprintf("%X", sha1.Sum(der)), CreationDate: cert.NotBefore.Format(time.RFC3339), ExpiryDate: cert.NotAfter.Format(time.RFC3339),
			})
		}
	}
	return p
}

func (p *parsedProvision) toGinH() gin.H {
	res := gin.H{"profile_type": p.ProfileType, "provisions_all_devices": p.ProvisionsAllDevices}
	for k, v := range map[string]string{"uuid": p.UUID, "name": p.Name, "app_id_name": p.AppIDName, "team_name": p.TeamName, "team_id": p.TeamID, "app_id_prefix": p.AppIDPrefix, "platform": p.Platform, "bundle_id": p.BundleID} {
		if v != "" {
			res[k] = v
		}
	}
	if !p.CreationDate.IsZero() {
		res["creation_date"] = p.CreationDate
	}
	if !p.ExpirationDate.IsZero() {
		res["expiration_date"] = p.ExpirationDate
	}
	if p.Entitlements != nil {
		res["entitlements"] = p.Entitlements
	}
	if len(p.ProvisionedDevices) > 0 {
		res["provisioned_devices"], res["device_count"] = p.ProvisionedDevices, len(p.ProvisionedDevices)
	}
	if len(p.Certificates) > 0 {
		res["certificates"] = p.Certificates
	}
	return res
}

func extractPlistFromCMS(data []byte) []byte {
	start := bytes.Index(data, []byte("<?xml"))
	if start < 0 {
		return nil
	}
	if end := bytes.Index(data[start:], []byte("</plist>")); end >= 0 {
		return data[start : start+end+len("</plist>")]
	}
	return nil
}

func determineProfileTypeTyped(allDev bool, ent map[string]any, devCount int) string {
	switch {
	case allDev:
		return "enterprise"
	case func() bool { v, _ := ent["get-task-allow"].(bool); return v }():
		return "development"
	case devCount > 0:
		return "ad-hoc"
	case func() bool { v, _ := ent["beta-reports-active"].(bool); return v }():
		return "app-store"
	default:
		return "distribution"
	}
}

func determineProfileType(m map[string]any) string {
	allDev, _ := m["ProvisionsAllDevices"].(bool)
	ent, _ := m["Entitlements"].(map[string]any)
	devs, _ := m["ProvisionedDevices"].([]any)
	return determineProfileTypeTyped(allDev, ent, len(devs))
}

type CertificateInfo struct {
	Name         string `json:"name"`
	SerialNumber string `json:"serial_number"`
	SHA1         string `json:"sha1"`
	CreationDate string `json:"creation_date"`
	ExpiryDate   string `json:"expiry_date"`
}
