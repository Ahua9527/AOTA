package handlers

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/avast/apkparser"
	"gorm.io/gorm"
	"howett.net/plist"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

type releaseSigningPolicy struct {
	Platform   string `json:"platform"`
	Identifier string `json:"identifier"`
	KeyAlias   string `json:"key_alias"`
}

// signingSource is where a variant's signing policy and materials come from:
// the database (admin-managed, encrypted) or AOTA_SIGNING_DIR.
type signingSource struct {
	policy  releaseSigningPolicy
	dir     string
	secrets []store.SigningSecret
	fromDB  bool
}

// findSigningSource prefers an explicit database policy, falls back to
// AOTA_SIGNING_DIR/<variant>/policy.json, and defaults iOS variants to
// server-side signing whenever a team iOS distribution identity is configured
// in the database (unless explicitly disabled via SigningPolicy.Disabled).
// A nil source means no signing.
func findSigningSource(db *gorm.DB, root, variantID, platform string) (*signingSource, error) {
	var p store.SigningPolicy
	if err := db.Where("variant_id = ?", variantID).Limit(1).Find(&p).Error; err != nil {
		return nil, errors.New("could not read the variant signing policy")
	}
	if p.VariantID != "" {
		if p.Disabled {
			return nil, nil
		}
		src := &signingSource{policy: releaseSigningPolicy{Platform: platform, Identifier: p.Identifier, KeyAlias: p.KeyAlias}, fromDB: true}
		if err := db.Where("scope IN ?", []string{teamSigningScope, variantID}).Find(&src.secrets).Error; err != nil {
			return nil, errors.New("could not read the signing materials")
		}
		return src, nil
	}
	if root != "" {
		absRoot, err := filepath.Abs(root)
		if err != nil {
			return nil, errors.New("signing directory is invalid")
		}
		if _, err := os.Stat(absRoot); err != nil {
			return nil, errors.New("signing directory is unavailable")
		}
		src := &signingSource{dir: filepath.Join(absRoot, variantID)}
		raw, err := os.ReadFile(filepath.Join(src.dir, "policy.json"))
		if err == nil {
			if err := json.Unmarshal(raw, &src.policy); err != nil || src.policy.Platform != platform {
				return nil, errors.New("variant signing policy is invalid")
			}
			return src, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("could not read the variant signing policy")
		}
	}
	if platform == "ios" {
		var secrets []store.SigningSecret
		if err := db.Where("scope IN ?", []string{teamSigningScope, variantID}).Find(&secrets).Error; err != nil {
			return nil, errors.New("could not read the signing materials")
		}
		if hasTeamIOSSigningIdentity(secrets) {
			var v store.Variant
			if err := db.Select("identifier").Where("id = ?", variantID).Limit(1).Find(&v).Error; err != nil {
				return nil, errors.New("could not read the variant metadata")
			}
			id := strings.TrimSpace(v.Identifier)
			if !signingIdentifier.MatchString(id) {
				id = ""
			}
			return &signingSource{
				policy:  releaseSigningPolicy{Platform: platform, Identifier: id},
				secrets: secrets,
				fromDB:  true,
			}, nil
		}
	}
	return nil, nil
}

// prepareSignedRelease signs filename in place when the variant has a signing
// policy. macOS packages pass through unchanged and only receive a read-only
// local stapled-ticket check.
func prepareSignedRelease(ctx context.Context, db *gorm.DB, cfg *config.Config, variantID, platform, filename string, settings store.SystemSettings) (bool, bool, error) {
	if platform == "macos" {
		return false, detectMacNotarization(filename), nil
	}
	src, err := findSigningSource(db, cfg.Server.SigningDir, variantID, platform)
	if err != nil {
		return false, false, err
	}
	if src == nil {
		return false, false, nil
	}
	var stage func(dir string) error
	var fetch func(string, *x509.Certificate, []byte) ([]byte, error)
	if src.fromDB {
		stage = func(dir string) error { return writeSigningMaterials(dir, cfg.Server.SecretKey, platform, src.secrets) }
		if platform == "ios" {
			fetch = adHocProfileFetcher(db, cfg.Server.SecretKey, settings, variantID)
		}
	}
	return signPackage(ctx, platform, filename, src.policy, src.dir, stage, fetch)
}

// signPackage applies a signing policy to filename in place. The materials are
// in dir, or stage writes them into a private directory. fetch, when set,
// renews iOS Ad Hoc profiles.
func signPackage(ctx context.Context, platform, filename string, policy releaseSigningPolicy, dir string, stage func(dir string) error, fetch func(string, *x509.Certificate, []byte) ([]byte, error)) (bool, bool, error) {
	input, err := filepath.Abs(filename)
	if err != nil {
		return true, false, errors.New("installation package path is invalid")
	}
	work, err := os.MkdirTemp(filepath.Dir(input), ".signing-")
	if err != nil {
		return true, false, errors.New("could not create a private signing directory")
	}
	defer os.RemoveAll(work)
	if stage != nil {
		dir = filepath.Join(work, "materials")
		if err := stage(dir); err != nil {
			return true, false, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Minute)
	defer cancel()

	output := filepath.Join(work, filepath.Base(input))
	var replace bool
	switch platform {
	case "android":
		replace, err = signAndroidRelease(ctx, work, dir, input, output, policy)
	case "ios":
		replace, err = signIOSRelease(ctx, work, dir, input, output, policy.Identifier, fetch)
	default:
		return true, false, errors.New("the variant platform does not support automatic signing")
	}
	if err != nil {
		return true, false, err
	}
	if replace {
		if err := os.Rename(output, input); err != nil {
			return true, false, errors.New("could not save the processed installation package")
		}
	}
	return true, false, nil
}

const (
	notarizationTicketMagic       = "s8ch"
	xarNotarizationTrailerMagic   = "t8lr"
	xarNotarizationTrailerSize    = 16
	dmgKolySize                   = 512
	dmgCodeSignatureOffset        = 296
	dmgCodeSignatureSize          = 304
	notarizationTicketSlot        = 0x10002
	codeSignatureSuperBlobMagic   = 0xfade0cc0
	codeSignatureBlobWrapperMagic = 0xfade0b01
)

// detectMacNotarization reports whether filename contains a locally stapled
// Apple notarization ticket. It never contacts Apple and never modifies the
// package. A missing or malformed ticket is simply reported as false.
func detectMacNotarization(filename string) bool {
	ext := detectFileExt(filename)
	if ext != ".dmg" && ext != ".pkg" && ext != ".zip" {
		return false
	}
	f, err := os.Open(filename)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return detectMacNotarizationReaderAt(ext, f, info.Size())
}

// detectMacNotarizationReaderAt reports whether a macOS package of length size
// readable via r contains a locally stapled Apple notarization ticket. Passing
// an S3 RangeReaderAt inspects remote packages with only tail Range reads
// instead of downloading the entire artifact.
func detectMacNotarizationReaderAt(ext string, r io.ReaderAt, size int64) bool {
	if r == nil || size <= 0 {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(ext)) {
	case ".dmg":
		return detectDMGNotarizationReaderAt(r, size)
	case ".pkg":
		return detectPKGNotarizationReaderAt(r, size)
	case ".zip":
		return detectZipNotarizationReaderAt(r, size)
	default:
		return false
	}
}

func readFullAt(r io.ReaderAt, p []byte, off int64) bool {
	n, err := r.ReadAt(p, off)
	return n == len(p) && (err == nil || errors.Is(err, io.EOF))
}

func detectDMGNotarization(filename string) bool {
	f, err := os.Open(filename)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return detectDMGNotarizationReaderAt(f, info.Size())
}

func detectDMGNotarizationReaderAt(r io.ReaderAt, size int64) bool {
	if r == nil || size < dmgKolySize {
		return false
	}

	var footer [dmgKolySize]byte
	if !readFullAt(r, footer[:], size-dmgKolySize) || string(footer[:4]) != "koly" {
		return false
	}
	signatureOffset := int64(binary.BigEndian.Uint64(footer[dmgCodeSignatureOffset : dmgCodeSignatureOffset+8]))
	signatureSize := int64(binary.BigEndian.Uint64(footer[dmgCodeSignatureSize : dmgCodeSignatureSize+8]))
	if signatureOffset < 0 || signatureSize < 12 || signatureOffset > size-signatureSize-dmgKolySize {
		return false
	}

	var header [12]byte
	if !readFullAt(r, header[:], signatureOffset) || binary.BigEndian.Uint32(header[:4]) != codeSignatureSuperBlobMagic {
		return false
	}
	totalSize := int64(binary.BigEndian.Uint32(header[4:8]))
	count := int64(binary.BigEndian.Uint32(header[8:12]))
	if totalSize < 12 || totalSize > signatureSize || count < 0 || count > (totalSize-12)/8 {
		return false
	}
	var index [8]byte
	var blobHeader [8]byte
	var magic [4]byte
	for i := int64(0); i < count; i++ {
		if !readFullAt(r, index[:], signatureOffset+12+i*8) {
			return false
		}
		if binary.BigEndian.Uint32(index[:4]) != notarizationTicketSlot {
			continue
		}
		blobOffset := int64(binary.BigEndian.Uint32(index[4:8]))
		if blobOffset < 12 || blobOffset > totalSize-8 {
			return false
		}
		if !readFullAt(r, blobHeader[:], signatureOffset+blobOffset) || binary.BigEndian.Uint32(blobHeader[:4]) != codeSignatureBlobWrapperMagic {
			return false
		}
		blobSize := int64(binary.BigEndian.Uint32(blobHeader[4:8]))
		if blobSize < 12 || blobOffset > totalSize-blobSize {
			return false
		}
		return readFullAt(r, magic[:], signatureOffset+blobOffset+8) && string(magic[:]) == notarizationTicketMagic
	}
	return false
}

func detectXARNotarization(filename string) bool {
	f, err := os.Open(filename)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return detectPKGNotarizationReaderAt(f, info.Size())
}

func detectPKGNotarizationReaderAt(r io.ReaderAt, size int64) bool {
	if r == nil || size < 2*xarNotarizationTrailerSize {
		return false
	}

	var trailer [xarNotarizationTrailerSize]byte
	if !readFullAt(r, trailer[:], size-xarNotarizationTrailerSize) || string(trailer[:4]) != xarNotarizationTrailerMagic {
		return false
	}
	if binary.LittleEndian.Uint16(trailer[6:8]) != 2 {
		return false
	}
	ticketSize := int64(binary.LittleEndian.Uint32(trailer[8:12]))
	ticketOffset := size - xarNotarizationTrailerSize - ticketSize
	terminatorOffset := ticketOffset - xarNotarizationTrailerSize
	if ticketSize < 4 || terminatorOffset < 0 {
		return false
	}
	var terminator [xarNotarizationTrailerSize]byte
	if !readFullAt(r, terminator[:], terminatorOffset) || string(terminator[:4]) != xarNotarizationTrailerMagic || binary.LittleEndian.Uint16(terminator[6:8]) != 1 || binary.LittleEndian.Uint32(terminator[8:12]) != 0 {
		return false
	}
	var ticketMagic [4]byte
	return readFullAt(r, ticketMagic[:], ticketOffset) && string(ticketMagic[:]) == notarizationTicketMagic
}

func detectZipNotarization(filename string) bool {
	f, err := os.Open(filename)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return detectZipNotarizationReaderAt(f, info.Size())
}

func detectZipNotarizationReaderAt(r io.ReaderAt, size int64) bool {
	if r == nil || size <= 0 {
		return false
	}
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return false
	}
	for _, entry := range zr.File {
		name := strings.TrimSuffix(entry.Name, "/")
		if !strings.HasSuffix(name, "/Contents/CodeResources") && !strings.HasSuffix(name, "/Contents/_CodeSignature/CodeResources") {
			continue
		}
		data := readZipLimited(entry, 1<<20)
		if bytes.HasPrefix(data, []byte(notarizationTicketMagic)) {
			return true
		}
	}
	return false
}

func signAndroidRelease(ctx context.Context, work, dir, input, output string, policy releaseSigningPolicy) (bool, error) {
	var manifest bytes.Buffer
	enc := xml.NewEncoder(&manifest)
	zipErr, _, manErr := apkparser.ParseApk(input, enc)
	if zipErr != nil || manErr != nil || enc.Flush() != nil {
		return false, errors.New("could not parse APK manifest")
	}
	var info struct {
		Package string `xml:"package,attr"`
	}
	if xml.Unmarshal(manifest.Bytes(), &info) != nil || policy.Identifier == "" || info.Package != policy.Identifier {
		return false, errors.New("APK package name does not match the signing policy")
	}
	const apkSigner = "/opt/aota-signing/apksigner.jar"
	verify := []string{"-jar", apkSigner, "verify"}
	unsigned, err := unsignedAPK(input)
	if err != nil {
		return false, errors.New("APK signature could not be verified; only unsigned APKs can be signed")
	}
	if !unsigned {
		if runSigningTool(ctx, work, "java", append(verify, input)...) == nil {
			return false, nil
		}
		return false, errors.New("APK signature could not be verified; only unsigned APKs can be signed")
	}
	if policy.KeyAlias == "" {
		return false, errors.New("Android signing policy requires a key alias")
	}
	if runSigningTool(ctx, work, "java", "-jar", apkSigner, "sign",
		"--ks", filepath.Join(dir, "android.keystore"), "--ks-key-alias", policy.KeyAlias,
		"--ks-pass", "file:"+filepath.Join(dir, "store-password"), "--key-pass", "file:"+filepath.Join(dir, "key-password"),
		"--debuggable-apk-permitted", "false", "--v4-signing-enabled", "false", "--out", output, input) != nil {
		return false, errors.New("Android signing failed; check the keystore, passwords, and APK")
	}
	if runSigningTool(ctx, work, "java", append(verify, output)...) != nil {
		return false, errors.New("signed APK failed verification")
	}
	return true, nil
}

func unsignedAPK(filename string) (bool, error) {
	zr, err := zip.OpenReader(filename)
	if err != nil {
		return false, err
	}
	defer zr.Close()
	for _, f := range zr.File {
		if name, ok := strings.CutPrefix(strings.ToUpper(f.Name), "META-INF/"); ok && !strings.Contains(name, "/") {
			switch path.Ext(name) {
			case ".SF", ".RSA", ".DSA", ".EC":
				return false, nil
			}
			if strings.HasPrefix(name, "SIG-") {
				return false, nil
			}
		}
	}
	f, err := os.Open(filename)
	if err != nil {
		return false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	tail := make([]byte, min(info.Size(), 22+65535))
	if _, err := f.ReadAt(tail, info.Size()-int64(len(tail))); err != nil {
		return false, err
	}
	for i := len(tail) - 22; i >= 0; i-- {
		if string(tail[i:i+4]) != "PK\x05\x06" || i+22+int(binary.LittleEndian.Uint16(tail[i+20:i+22])) != len(tail) {
			continue
		}
		off := int64(binary.LittleEndian.Uint32(tail[i+16 : i+20]))
		if off < 16 || off >= info.Size() || off == 0xffffffff {
			break
		}
		var magic [16]byte
		if _, err := f.ReadAt(magic[:], off-16); err != nil {
			return false, err
		}
		return string(magic[:]) != "APK Sig Block 42", nil
	}
	return false, errors.New("could not determine APK signing state")
}

// signIOSRelease re-signs Ad Hoc IPAs for Ad Hoc distribution; other builds
// are published as uploaded. fetchProfile is set only for database-managed
// signing, which also accepts unsigned and development IPAs, requires
// extensions under the bound bundle ID, and lets fetchProfile keep or replace
// each stored profile (nil when missing or invalid).
func signIOSRelease(ctx context.Context, work, dir, input, output, identifier string, fetchProfile func(string, *x509.Certificate, []byte) ([]byte, error)) (bool, error) {
	managed := fetchProfile != nil
	if identifier == "" && !managed {
		return false, errors.New("IPA bundle identifier does not match the signing policy")
	}
	bundles, mainID, err := readIPABundles(input, identifier)
	if err != nil {
		return false, err
	}
	if identifier == "" {
		identifier = mainID
	}
	main := bundles[identifier]
	if len(main) == 0 && !managed {
		return false, errors.New("IPA has no embedded profile to identify its distribution type")
	}
	if len(main) > 0 {
		var current map[string]any
		if _, err := plist.Unmarshal(extractPlistFromCMS(main), &current); err != nil {
			return false, errors.New("IPA embedded provisioning profile could not be read")
		}
		if t := determineProfileType(current); t != "ad-hoc" && (!managed || t != "development") {
			return false, nil
		}
	}
	for id := range bundles {
		if managed && id != identifier && !strings.HasPrefix(id, identifier+".") {
			return false, fmt.Errorf("extension bundle ID %s is not under the signed bundle ID %s", id, identifier)
		}
	}
	bundlePath := filepath.Join(work, "distribution.pem")
	// A certificate AOTA requested itself is staged as PEM, not p12.
	generated := filepath.Join(dir, "distribution.pem")
	if _, err := os.Stat(generated); managed && err == nil {
		bundlePath = generated
	} else if runSigningTool(ctx, work, "openssl", "pkcs12", "-in", filepath.Join(dir, "distribution.p12"),
		"-passin", "file:"+filepath.Join(dir, "password"), "-noenc", "-out", bundlePath) != nil {
		return false, errors.New("could not open the iOS distribution identity")
	}
	certPEM, err := os.ReadFile(bundlePath)
	if err != nil {
		return false, errors.New("could not read the iOS distribution certificate")
	}
	cert := signingLeaf(certPEM)
	if cert == nil || time.Now().Before(cert.NotBefore) || !time.Now().Before(cert.NotAfter) {
		return false, errors.New("iOS distribution certificate is invalid or expired")
	}
	key := filepath.Join(work, "distribution.p12")
	if runSigningTool(ctx, work, "openssl", "pkcs12", "-export", "-in", bundlePath, "-passout", "pass:", "-out", key) != nil {
		return false, errors.New("could not stage the iOS distribution identity")
	}
	if os.Remove(bundlePath) != nil {
		return false, errors.New("could not remove the temporary PEM identity")
	}
	ids := make([]string, 0, len(bundles))
	for id := range bundles {
		if id != identifier {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	ids = append([]string{identifier}, ids...)
	profiles := make(map[string][]byte, len(bundles))
	args := []string{"-k", key, "-t", work, "-z", "6"}
	for _, id := range ids {
		pPath := filepath.Join(dir, "profiles", id+".mobileprovision")
		prof, err := os.ReadFile(pPath)
		if managed {
			var current []byte
			if err == nil && validAdHocProfile(prof, id, cert) {
				current = prof
			}
			if prof, err = fetchProfile(id, cert, current); err != nil {
				return false, fmt.Errorf("could not create an Ad Hoc profile for %s: %w", id, err)
			}
			if !bytes.Equal(prof, current) {
				if err = os.WriteFile(pPath, prof, 0o600); err != nil {
					return false, errors.New("could not stage the Ad Hoc profile")
				}
			}
		}
		if err != nil || !validAdHocProfile(prof, id, cert) {
			return false, fmt.Errorf("valid Ad Hoc profile matching the signing certificate is required for %s", id)
		}
		profiles[id] = prof
		args = append(args, "-m", pPath)
	}
	if runSigningTool(ctx, work, "zsign", append(args, "-o", output, input)...) != nil {
		return false, errors.New("iOS re-signing failed; check profiles and bundled extensions")
	}
	signed, _, err := readIPABundles(output, identifier)
	if err != nil || len(bundles) != len(signed) {
		return false, errors.New("re-signed IPA bundle check failed")
	}
	for id, prof := range signed {
		if !bytes.Equal(prof, profiles[id]) {
			return false, fmt.Errorf("re-signed IPA did not embed the expected profile for %s", id)
		}
	}
	return true, nil
}

func signingLeaf(contents []byte) *x509.Certificate {
	for block, rest := pem.Decode(contents); block != nil; block, rest = pem.Decode(rest) {
		if block.Type == "CERTIFICATE" {
			if cert, err := x509.ParseCertificate(block.Bytes); err == nil && !cert.IsCA {
				return cert
			}
		}
	}
	return nil
}

func readIPABundles(filename, identifier string) (map[string][]byte, string, error) {
	zr, err := zip.OpenReader(filename)
	if err != nil {
		return nil, "", errors.New("could not open IPA")
	}
	defer zr.Close()
	files := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		m := strings.TrimSuffix(f.Name, "/")
		if m == "." || m == ".." || path.Clean(m) != m || strings.HasPrefix(m, "/") ||
			strings.HasPrefix(m, "../") || strings.ContainsAny(m, "\\:\x00") ||
			strings.TrimSpace(m) != m || f.Mode()&os.ModeSymlink != 0 {
			return nil, "", errors.New("IPA contains an unsupported archive entry")
		}
		if _, exists := files[f.Name]; exists {
			return nil, "", errors.New("IPA contains duplicate archive entries")
		}
		files[f.Name] = f
	}
	bundles := make(map[string][]byte)
	main := ""
	for name, f := range files {
		if !strings.HasPrefix(name, "Payload/") || path.Base(name) != "Info.plist" {
			continue
		}
		bp := path.Dir(name)
		if !strings.HasSuffix(bp, ".app") && !strings.HasSuffix(bp, ".appex") {
			continue
		}
		var info struct {
			ID         string `plist:"CFBundleIdentifier"`
			Executable string `plist:"CFBundleExecutable"`
		}
		if _, err := plist.Unmarshal(readZipLimited(f, 5<<20), &info); err != nil ||
			info.ID == "" || info.ID == "." || info.ID == ".." || info.ID != path.Base(info.ID) || strings.ContainsAny(info.ID, "\\:\x00") {
			return nil, "", errors.New("IPA contains invalid bundle metadata")
		}
		if _, dup := bundles[info.ID]; dup || info.Executable == "" || info.Executable != path.Base(info.Executable) || files[bp+"/"+info.Executable] == nil {
			return nil, "", errors.New("IPA contains invalid or duplicate app bundles")
		}
		if path.Dir(bp) == "Payload" && strings.HasSuffix(bp, ".app") {
			if main != "" {
				return nil, "", errors.New("IPA contains multiple main app bundles")
			}
			main = info.ID
		}
		bundles[info.ID] = readZipLimited(files[bp+"/embedded.mobileprovision"], 5<<20)
	}
	if main == "" || (identifier != "" && main != identifier) {
		return nil, "", errors.New("IPA bundle identifier does not match the signing policy")
	}
	if identifier == "" && !signingIdentifier.MatchString(main) {
		return nil, "", errors.New("IPA bundle identifier is invalid")
	}
	return bundles, main, nil
}

func validAdHocProfile(data []byte, identifier string, cert *x509.Certificate) bool {
	var profile map[string]any
	if _, err := plist.Unmarshal(extractPlistFromCMS(data), &profile); err != nil || determineProfileType(profile) != "ad-hoc" {
		return false
	}
	exp, _ := profile["ExpirationDate"].(time.Time)
	ent, _ := profile["Entitlements"].(map[string]any)
	appID, _ := ent["application-identifier"].(string)
	_, bid, _ := strings.Cut(appID, ".")
	if bid != identifier || !time.Now().Before(exp) {
		return false
	}
	certs, _ := profile["DeveloperCertificates"].([]any)
	for _, item := range certs {
		if der, ok := item.([]byte); ok && bytes.Equal(der, cert.Raw) {
			return true
		}
	}
	return false
}

func runSigningTool(ctx context.Context, work, tool string, args ...string) error {
	cmd := exec.CommandContext(ctx, tool, args...)
	cmd.Dir = work
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + work, "TMPDIR=" + work, "LANG=C.UTF-8"}
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !(tool == "java" && len(args) > 2 && args[2] == "verify") {
			log.Printf("[signing] %s failed: %v", tool, err)
		}
		return err
	}
	return nil
}
