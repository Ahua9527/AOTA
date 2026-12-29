package cli

import (
	"archive/zip"
	"bytes"
	"crypto/sha1"
	"crypto/x509"
	"encoding/xml"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/avast/apkparser"
	"howett.net/plist"
)

const maxLocalArchiveMemberBytes = 16 << 20

type localIPAIconGroup struct {
	Primary struct {
		Name  string   `plist:"CFBundleIconName"`
		Files []string `plist:"CFBundleIconFiles"`
	} `plist:"CFBundlePrimaryIcon"`
}

type localIPAInfoPlist struct {
	BundleID    string            `plist:"CFBundleIdentifier"`
	Version     string            `plist:"CFBundleShortVersionString"`
	Build       string            `plist:"CFBundleVersion"`
	DisplayName string            `plist:"CFBundleDisplayName"`
	Name        string            `plist:"CFBundleName"`
	MinOS       string            `plist:"MinimumOSVersion"`
	IconName    string            `plist:"CFBundleIconName"`
	Icons       localIPAIconGroup `plist:"CFBundleIcons"`
	IconsIPad   localIPAIconGroup `plist:"CFBundleIcons~ipad"`
}

type localProvisionPlist struct {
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

type localCertInfo struct {
	Name         string `json:"name"`
	SerialNumber string `json:"serial_number"`
	SHA1         string `json:"sha1"`
	CreationDate string `json:"creation_date"`
	ExpiryDate   string `json:"expiry_date"`
}

// parseAppLocal inspects .ipa and .apk packages locally in pure Go without
// uploading the package over the network, matching the server /admin/api/parse-app
// JSON fields.
func parseAppLocal(filePath string, fileSize int64) (map[string]any, error) {
	origName := filepath.Base(filePath)
	switch DetectFileExt(filePath) {
	case ".ipa":
		return parseIPALocal(filePath, origName, fileSize)
	case ".apk":
		return parseAPKLocal(filePath, origName, fileSize)
	default:
		return nil, fmt.Errorf("unsupported file type for local parse: %s", origName)
	}
}

func readZipMemberLimited(f *zip.File, maxSize int64) []byte {
	if f == nil || f.UncompressedSize64 > uint64(maxSize) {
		return nil
	}
	rc, err := f.Open()
	if err != nil {
		return nil
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxSize+1))
	if err != nil || int64(len(data)) > maxSize {
		return nil
	}
	return data
}

func parseIPALocal(filePath, origFilename string, fileSize int64) (map[string]any, error) {
	zr, err := zip.OpenReader(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read IPA: %w", err)
	}
	defer zr.Close()

	var plistFile, provFile *zip.File
	var appDir string
	for _, f := range zr.File {
		if strings.HasPrefix(f.Name, "Payload/") && strings.HasSuffix(f.Name, ".app/Info.plist") && strings.Count(f.Name, "/") == 2 {
			plistFile = f
			appDir = filepath.Dir(f.Name)
			break
		}
	}
	if plistFile == nil {
		return nil, fmt.Errorf("Info.plist not found")
	}
	plistData := readZipMemberLimited(plistFile, maxLocalArchiveMemberBytes)
	if plistData == nil {
		return nil, fmt.Errorf("Info.plist too large or unreadable")
	}
	var info localIPAInfoPlist
	if _, err := plist.Unmarshal(plistData, &info); err != nil {
		return nil, fmt.Errorf("failed to parse Info.plist: %w", err)
	}

	prefix := appDir + "/"
	provPath := prefix + "embedded.mobileprovision"
	assetsCarPath := prefix + "Assets.car"
	hasIcon := false
	for _, f := range zr.File {
		if f.Name == provPath {
			provFile = f
		}
		if !hasIcon {
			if f.Name == assetsCarPath {
				hasIcon = true
			} else if strings.HasPrefix(f.Name, prefix) && !strings.Contains(f.Name[len(prefix):], "/") {
				low := strings.ToLower(f.Name[len(prefix):])
				if strings.HasSuffix(low, ".png") && (strings.Contains(low, "appicon") || strings.HasPrefix(low, "icon")) {
					hasIcon = true
				}
			}
		}
	}
	if !hasIcon {
		for _, base := range append(append([]string(nil), info.Icons.Primary.Files...), info.IconsIPad.Primary.Files...) {
			base = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(base), ".png"))
			if base == "" {
				continue
			}
			for _, f := range zr.File {
				if strings.HasPrefix(f.Name, prefix) && !strings.Contains(f.Name[len(prefix):], "/") {
					low := strings.ToLower(f.Name[len(prefix):])
					if strings.HasPrefix(low, base) && strings.HasSuffix(low, ".png") {
						hasIcon = true
						break
					}
				}
			}
			if hasIcon {
				break
			}
		}
	}

	res := map[string]any{
		"platform":  "ios",
		"bundle_id": info.BundleID,
		"version":   info.Version,
		"build":     info.Build,
		"app_name":  firstNonEmpty(info.DisplayName, info.Name),
		"min_os":    "iOS " + info.MinOS,
		"file_size": fileSize,
		"file_name": origFilename,
	}
	if hasIcon {
		res["has_icon"] = true
	}
	if provFile != nil {
		if prof := parseMobileProvisionLocal(readZipMemberLimited(provFile, maxLocalArchiveMemberBytes)); prof != nil {
			res["provisioning_profile"] = prof
		}
	}
	return res, nil
}

func parseMobileProvisionLocal(raw []byte) map[string]any {
	start := bytes.Index(raw, []byte("<?xml"))
	if start < 0 {
		return nil
	}
	end := bytes.Index(raw[start:], []byte("</plist>"))
	if end < 0 {
		return nil
	}
	var r localProvisionPlist
	if _, err := plist.Unmarshal(raw[start:start+end+len("</plist>")], &r); err != nil {
		return nil
	}
	profileType := determineLocalProfileType(r.ProvisionsAllDevices, r.Entitlements, len(r.ProvisionedDevices))
	res := map[string]any{
		"profile_type":           profileType,
		"provisions_all_devices": r.ProvisionsAllDevices,
	}
	teamID, appIDPrefix, bundleID := "", "", ""
	if len(r.TeamID) > 0 {
		teamID = r.TeamID[0]
	}
	if len(r.AppIDPrefix) > 0 {
		appIDPrefix = r.AppIDPrefix[0]
	}
	if appID, ok := r.Entitlements["application-identifier"].(string); ok {
		_, bundleID, _ = strings.Cut(appID, ".")
	}
	for k, v := range map[string]string{
		"uuid":          r.UUID,
		"name":          r.Name,
		"app_id_name":   r.AppIDName,
		"team_name":     r.TeamName,
		"team_id":       teamID,
		"app_id_prefix": appIDPrefix,
		"platform":      strings.Join(r.Platform, ", "),
		"bundle_id":     bundleID,
	} {
		if v != "" {
			res[k] = v
		}
	}
	if !r.CreationDate.IsZero() {
		res["creation_date"] = r.CreationDate
	}
	if !r.ExpirationDate.IsZero() {
		res["expiration_date"] = r.ExpirationDate
	}
	if r.Entitlements != nil {
		res["entitlements"] = r.Entitlements
	}
	if len(r.ProvisionedDevices) > 0 {
		res["provisioned_devices"] = r.ProvisionedDevices
		res["device_count"] = len(r.ProvisionedDevices)
	}
	var certs []localCertInfo
	for _, der := range r.DeveloperCertificates {
		if cert, err := x509.ParseCertificate(der); err == nil {
			certs = append(certs, localCertInfo{
				Name:         cert.Subject.CommonName,
				SerialNumber: cert.SerialNumber.Text(16),
				SHA1:         fmt.Sprintf("%X", sha1.Sum(der)),
				CreationDate: cert.NotBefore.Format(time.RFC3339),
				ExpiryDate:   cert.NotAfter.Format(time.RFC3339),
			})
		}
	}
	if len(certs) > 0 {
		res["certificates"] = certs
	}
	return res
}

func determineLocalProfileType(allDev bool, ent map[string]any, devCount int) string {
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

func parseAPKLocal(filePath, origFilename string, fileSize int64) (map[string]any, error) {
	zr, err := apkparser.OpenZip(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to open APK: %w", err)
	}
	defer zr.Close()

	var buf bytes.Buffer
	enc := xml.NewEncoder(&buf)
	if _, manErr := apkparser.ParseApkWithZip(zr, enc); manErr != nil {
		return nil, fmt.Errorf("failed to parse AndroidManifest.xml: %w", manErr)
	}
	_ = enc.Flush()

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
	if err := xml.Unmarshal(buf.Bytes(), &man); err != nil {
		return nil, err
	}
	appLabel := man.Application.Label
	if appLabel == "" && man.Package != "" {
		parts := strings.Split(man.Package, ".")
		if last := parts[len(parts)-1]; last != "" {
			appLabel = strings.ToUpper(last[:1]) + last[1:]
		}
	}
	res := map[string]any{
		"platform":     "android",
		"package_name": man.Package,
		"version_name": man.VersionName,
		"version_code": man.VersionCode,
		"app_name":     appLabel,
		"file_size":    fileSize,
		"file_name":    origFilename,
	}
	if man.UsesSDK.MinSDK != "" {
		res["min_sdk"] = "Android " + man.UsesSDK.MinSDK
	}
	if man.UsesSDK.TargetSDK != "" {
		res["target_sdk"] = "Android " + man.UsesSDK.TargetSDK
	}
	if apkHasIconResource(zr, man.Application.Icon, man.Application.RoundIcon) {
		res["has_icon"] = true
	}
	return res, nil
}

func apkHasIconResource(zr *apkparser.ZipReader, iconRef, roundIconRef string) bool {
	for _, ref := range []string{iconRef, roundIconRef} {
		if ref != "" && zr.File[ref] != nil {
			return true
		}
	}
	for name := range zr.File {
		low := strings.ToLower(name)
		if !strings.HasPrefix(low, "res/mipmap") && !strings.HasPrefix(low, "res/drawable") {
			continue
		}
		if strings.HasSuffix(low, ".png") || strings.HasSuffix(low, ".webp") || strings.HasSuffix(low, ".jpg") || strings.HasSuffix(low, ".jpeg") {
			return true
		}
	}
	return false
}
