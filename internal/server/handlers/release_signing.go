package handlers

import (
	"archive/zip"
	"bufio"
	"bytes"
	"compress/flate"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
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

// signedReleaseResult carries metadata computed while signing so callers such
// as resignIOSRelease can skip redundant disk copies, ZIP reads, and re-hashing.
type signedReleaseResult struct {
	Signed      bool
	Notarized   bool
	Replaced    bool
	SHA256      string
	Size        int64
	MainProfile []byte
}

// prepareSignedRelease signs filename in place when the variant has a signing
// policy. macOS packages pass through unchanged and only receive a read-only
// local stapled-ticket check.
func prepareSignedRelease(ctx context.Context, db *gorm.DB, cfg *config.Config, variantID, platform, filename string, settings store.SystemSettings) (bool, bool, error) {
	res, err := prepareSignedReleaseTo(ctx, db, cfg, variantID, platform, filename, "", settings)
	return res.Signed, res.Notarized, err
}

// prepareSignedReleaseTo signs inputPath according to the variant's policy.
// When outputPath is empty or equals inputPath, inputPath is replaced in place;
// otherwise inputPath is read-only and the signed output is written atomically
// to outputPath.
func prepareSignedReleaseTo(ctx context.Context, db *gorm.DB, cfg *config.Config, variantID, platform, inputPath, outputPath string, settings store.SystemSettings) (signedReleaseResult, error) {
	if platform == "macos" {
		return signedReleaseResult{Notarized: detectMacNotarization(inputPath)}, nil
	}
	src, err := findSigningSource(db, cfg.Server.SigningDir, variantID, platform)
	if err != nil {
		return signedReleaseResult{}, err
	}
	if src == nil {
		return signedReleaseResult{}, nil
	}
	var stage func(dir string) error
	var fetch func(string, *x509.Certificate, []byte) ([]byte, error)
	if src.fromDB {
		stage = func(dir string) error { return writeSigningMaterials(dir, cfg.Server.SecretKey, platform, src.secrets) }
		if platform == "ios" {
			fetch = adHocProfileFetcher(db, cfg.Server.SecretKey, settings, variantID)
		}
	}
	return signPackageTo(ctx, platform, inputPath, outputPath, src.policy, src.dir, stage, fetch)
}

// signPackage applies a signing policy to filename in place. The materials are
// in dir, or stage writes them into a private directory. fetch, when set,
// renews iOS Ad Hoc profiles.
func signPackage(ctx context.Context, platform, filename string, policy releaseSigningPolicy, dir string, stage func(dir string) error, fetch func(string, *x509.Certificate, []byte) ([]byte, error)) (bool, bool, error) {
	res, err := signPackageTo(ctx, platform, filename, "", policy, dir, stage, fetch)
	return res.Signed, res.Notarized, err
}

func signPackageTo(ctx context.Context, platform, inputPath, outputPath string, policy releaseSigningPolicy, dir string, stage func(dir string) error, fetch func(string, *x509.Certificate, []byte) ([]byte, error)) (signedReleaseResult, error) {
	res := signedReleaseResult{Signed: true}
	input, err := filepath.Abs(inputPath)
	if err != nil {
		return res, errors.New("installation package path is invalid")
	}
	target := input
	if outputPath != "" {
		target, err = filepath.Abs(outputPath)
		if err != nil {
			return res, errors.New("output package path is invalid")
		}
	}
	work, err := os.MkdirTemp(filepath.Dir(target), ".signing-")
	if err != nil {
		return res, errors.New("could not create a private signing directory")
	}
	defer os.RemoveAll(work)
	if stage != nil {
		dir = filepath.Join(work, "materials")
		if err := stage(dir); err != nil {
			return res, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Minute)
	defer cancel()

	output := filepath.Join(work, filepath.Base(target))
	switch platform {
	case "android":
		res.Replaced, err = signAndroidRelease(ctx, work, dir, input, output, policy)
	case "ios":
		var iosRes signedReleaseResult
		iosRes, err = signIOSRelease(ctx, work, dir, input, output, policy.Identifier, fetch)
		res.Replaced = iosRes.Replaced
		res.SHA256 = iosRes.SHA256
		res.Size = iosRes.Size
		res.MainProfile = iosRes.MainProfile
	default:
		return res, errors.New("the variant platform does not support automatic signing")
	}
	if err != nil {
		return res, err
	}
	if res.Replaced {
		if err := os.Rename(output, target); err != nil {
			return res, errors.New("could not save the processed installation package")
		}
	}
	return res, nil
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

type iosIdentityCacheEntry struct {
	cert *x509.Certificate
	p12  []byte
}

const maxIOSIdentityCacheEntries = 16

// iosIdentityCache caches the leaf certificate and empty-password PKCS#12 bytes
// derived from a team identity so repeated re-signs avoid spawning two openssl
// pkcs12 subprocesses per release. Keys are SHA-256 digests of the raw inputs.
var iosIdentityCache = struct {
	sync.Mutex
	order   [][32]byte
	entries map[[32]byte]iosIdentityCacheEntry
}{entries: make(map[[32]byte]iosIdentityCacheEntry)}

func getCachedIOSIdentity(key [32]byte) (iosIdentityCacheEntry, bool) {
	iosIdentityCache.Lock()
	defer iosIdentityCache.Unlock()
	ent, ok := iosIdentityCache.entries[key]
	if !ok {
		return iosIdentityCacheEntry{}, false
	}
	now := time.Now()
	if ent.cert == nil || now.Before(ent.cert.NotBefore) || !now.Before(ent.cert.NotAfter) {
		delete(iosIdentityCache.entries, key)
		return iosIdentityCacheEntry{}, false
	}
	return ent, true
}

func putCachedIOSIdentity(key [32]byte, cert *x509.Certificate, p12 []byte) {
	iosIdentityCache.Lock()
	defer iosIdentityCache.Unlock()
	if _, exists := iosIdentityCache.entries[key]; !exists {
		if len(iosIdentityCache.order) >= maxIOSIdentityCacheEntries {
			evict := iosIdentityCache.order[0]
			iosIdentityCache.order = iosIdentityCache.order[1:]
			delete(iosIdentityCache.entries, evict)
		}
		iosIdentityCache.order = append(iosIdentityCache.order, key)
	}
	cp := make([]byte, len(p12))
	copy(cp, p12)
	iosIdentityCache.entries[key] = iosIdentityCacheEntry{cert: cert, p12: cp}
}

func resetIOSIdentityCache() {
	iosIdentityCache.Lock()
	defer iosIdentityCache.Unlock()
	iosIdentityCache.order = nil
	iosIdentityCache.entries = make(map[[32]byte]iosIdentityCacheEntry)
}

func stageIOSIdentity(ctx context.Context, work, dir string, managed bool) (*x509.Certificate, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	keyPath := filepath.Join(work, "distribution.p12")
	generated := filepath.Join(dir, "distribution.pem")
	if managed {
		if pemBytes, err := os.ReadFile(generated); err == nil {
			h := sha256.New()
			_, _ = h.Write([]byte("pem\x00"))
			_, _ = h.Write(pemBytes)
			var cacheKey [32]byte
			copy(cacheKey[:], h.Sum(nil))
			if ent, ok := getCachedIOSIdentity(cacheKey); ok {
				if err := os.WriteFile(keyPath, ent.p12, 0o600); err != nil {
					return nil, "", errors.New("could not stage the iOS distribution identity")
				}
				if os.Remove(generated) != nil {
					return nil, "", errors.New("could not remove the temporary PEM identity")
				}
				return ent.cert, keyPath, nil
			}
			cert := signingLeaf(pemBytes)
			if cert == nil || time.Now().Before(cert.NotBefore) || !time.Now().Before(cert.NotAfter) {
				return nil, "", errors.New("iOS distribution certificate is invalid or expired")
			}
			if runSigningTool(ctx, work, "openssl", "pkcs12", "-export", "-in", generated, "-passout", "pass:", "-out", keyPath) != nil {
				return nil, "", errors.New("could not stage the iOS distribution identity")
			}
			if os.Remove(generated) != nil {
				return nil, "", errors.New("could not remove the temporary PEM identity")
			}
			if p12Out, err := os.ReadFile(keyPath); err == nil && len(p12Out) > 0 {
				putCachedIOSIdentity(cacheKey, cert, p12Out)
			}
			return cert, keyPath, nil
		}
	}

	p12Src := filepath.Join(dir, "distribution.p12")
	passSrc := filepath.Join(dir, "password")
	p12Raw, err1 := os.ReadFile(p12Src)
	passRaw, err2 := os.ReadFile(passSrc)
	if err1 != nil || err2 != nil {
		return nil, "", errors.New("could not open the iOS distribution identity")
	}
	h := sha256.New()
	_, _ = h.Write([]byte("p12\x00"))
	var lenBuf [8]byte
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(p12Raw)))
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write(p12Raw)
	_, _ = h.Write(passRaw)
	var cacheKey [32]byte
	copy(cacheKey[:], h.Sum(nil))
	if ent, ok := getCachedIOSIdentity(cacheKey); ok {
		if err := os.WriteFile(keyPath, ent.p12, 0o600); err != nil {
			return nil, "", errors.New("could not stage the iOS distribution identity")
		}
		return ent.cert, keyPath, nil
	}

	bundlePath := filepath.Join(work, "distribution.pem")
	if runSigningTool(ctx, work, "openssl", "pkcs12", "-in", p12Src,
		"-passin", "file:"+passSrc, "-noenc", "-out", bundlePath) != nil {
		return nil, "", errors.New("could not open the iOS distribution identity")
	}
	certPEM, err := os.ReadFile(bundlePath)
	if err != nil {
		return nil, "", errors.New("could not read the iOS distribution certificate")
	}
	cert := signingLeaf(certPEM)
	if cert == nil || time.Now().Before(cert.NotBefore) || !time.Now().Before(cert.NotAfter) {
		return nil, "", errors.New("iOS distribution certificate is invalid or expired")
	}
	if runSigningTool(ctx, work, "openssl", "pkcs12", "-export", "-in", bundlePath, "-passout", "pass:", "-out", keyPath) != nil {
		return nil, "", errors.New("could not stage the iOS distribution identity")
	}
	if os.Remove(bundlePath) != nil {
		return nil, "", errors.New("could not remove the temporary PEM identity")
	}
	if p12Out, err := os.ReadFile(keyPath); err == nil && len(p12Out) > 0 {
		putCachedIOSIdentity(cacheKey, cert, p12Out)
	}
	return cert, keyPath, nil
}

var windowReadBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 1024*1024)
		return &buf
	},
}

// windowReaderAt caches a 1 MiB sequential read-ahead window over an io.ReaderAt
// (such as *os.File). During sequential ZIP scanning and raw-copy repacking,
// this collapses thousands of tiny findBodyOffset + OpenRaw pread(2) syscalls
// into ~1 MiB sequential reads. Set bypass=true during parallel extraction so
// concurrent workers call the underlying pread directly without contention.
type windowReaderAt struct {
	r      io.ReaderAt
	bufPtr *[]byte
	buf    []byte
	off    int64
	n      int
	bypass atomic.Bool
}

func newWindowReaderAt(r io.ReaderAt) *windowReaderAt {
	bp := windowReadBufPool.Get().(*[]byte)
	return &windowReaderAt{r: r, bufPtr: bp, buf: *bp}
}

func (w *windowReaderAt) Close() {
	if w.bufPtr != nil {
		windowReadBufPool.Put(w.bufPtr)
		w.bufPtr = nil
		w.buf = nil
	}
}

func (w *windowReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if w.bypass.Load() || len(p) == 0 || len(p) > len(w.buf) {
		return w.r.ReadAt(p, off)
	}
	if off >= w.off && off+int64(len(p)) <= w.off+int64(w.n) {
		return copy(p, w.buf[off-w.off:]), nil
	}
	n, err := w.r.ReadAt(w.buf, off)
	w.off = off
	w.n = n
	if n >= len(p) {
		return copy(p, w.buf[:len(p)]), nil
	}
	copied := copy(p, w.buf[:n])
	if err == nil {
		err = io.EOF
	}
	return copied, err
}

func openBufferedZipReader(filename string) (*zip.Reader, *windowReaderAt, func() error, error) {
	f, err := os.Open(filename)
	if err != nil {
		return nil, nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, nil, err
	}
	wra := newWindowReaderAt(f)
	zr, err := zip.NewReader(wra, info.Size())
	if err != nil {
		wra.Close()
		_ = f.Close()
		return nil, nil, nil, err
	}
	cleanup := func() error {
		wra.Close()
		return f.Close()
	}
	return zr, wra, cleanup, nil
}

// signIOSRelease re-signs Ad Hoc IPAs for Ad Hoc distribution; other builds
// are published as uploaded. fetchProfile is set only for database-managed
// signing, which also accepts unsigned and development IPAs, requires
// extensions under the bound bundle ID, and lets fetchProfile keep or replace
// each stored profile (nil when missing or invalid).
func signIOSRelease(ctx context.Context, work, dir, input, output, identifier string, fetchProfile func(string, *x509.Certificate, []byte) ([]byte, error)) (signedReleaseResult, error) {
	managed := fetchProfile != nil
	if identifier == "" && !managed {
		return signedReleaseResult{}, errors.New("IPA bundle identifier does not match the signing policy")
	}
	zr, wra, closeZip, err := openBufferedZipReader(input)
	if err != nil {
		return signedReleaseResult{}, errors.New("could not open IPA")
	}
	defer closeZip()

	ins, err := inspectIPABundles(zr, identifier)
	if err != nil {
		return signedReleaseResult{}, err
	}
	if identifier == "" {
		identifier = ins.mainID
	}
	main := ins.bundles[identifier]
	if len(main) == 0 && !managed {
		return signedReleaseResult{}, errors.New("IPA has no embedded profile to identify its distribution type")
	}
	if len(main) > 0 {
		var current map[string]any
		if _, err := plist.Unmarshal(extractPlistFromCMS(main), &current); err != nil {
			return signedReleaseResult{}, errors.New("IPA embedded provisioning profile could not be read")
		}
		if t := determineProfileType(current); t != "ad-hoc" && (!managed || t != "development") {
			return signedReleaseResult{Replaced: false}, nil
		}
	}
	for id := range ins.bundles {
		if managed && id != identifier && !strings.HasPrefix(id, identifier+".") {
			return signedReleaseResult{}, fmt.Errorf("extension bundle ID %s is not under the signed bundle ID %s", id, identifier)
		}
	}
	cert, key, err := stageIOSIdentity(ctx, work, dir, managed)
	if err != nil {
		return signedReleaseResult{}, err
	}
	ids := make([]string, 0, len(ins.bundles))
	for id := range ins.bundles {
		if id != identifier {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	ids = append([]string{identifier}, ids...)
	profiles := make(map[string][]byte, len(ins.bundles))
	profilePaths := make([]string, 0, len(ids))
	for _, id := range ids {
		pPath := filepath.Join(dir, "profiles", id+".mobileprovision")
		prof, err := os.ReadFile(pPath)
		if managed {
			var current []byte
			if err == nil && validAdHocProfile(prof, id, cert) {
				current = prof
			}
			if prof, err = fetchProfile(id, cert, current); err != nil {
				return signedReleaseResult{}, fmt.Errorf("could not create an Ad Hoc profile for %s: %w", id, err)
			}
			if !bytes.Equal(prof, current) {
				if err = os.WriteFile(pPath, prof, 0o600); err != nil {
					return signedReleaseResult{}, errors.New("could not stage the Ad Hoc profile")
				}
			}
		}
		if err != nil || !validAdHocProfile(prof, id, cert) {
			return signedReleaseResult{}, fmt.Errorf("valid Ad Hoc profile matching the signing certificate is required for %s", id)
		}
		profiles[id] = prof
		profilePaths = append(profilePaths, pPath)
	}

	if iosResignFastZipEnabled() && allBundlesInsideMainApp(ins) {
		res, err := signIOSReleaseDirectoryFastPath(ctx, work, zr, wra, ins, identifier, key, profilePaths, profiles, output)
		if err == nil {
			return res, nil
		}
		if ctx.Err() != nil ||
			errors.Is(err, context.Canceled) ||
			errors.Is(err, context.DeadlineExceeded) ||
			errors.Is(err, errFastPathSecurityRejection) {
			return signedReleaseResult{}, err
		}
		log.Printf("[signing] iOS directory fast-path failed (%v); falling back to legacy zsign -o", err)
		_ = os.RemoveAll(filepath.Join(work, "extracted"))
		_ = os.RemoveAll(filepath.Join(work, ".zsign_cache"))
		_ = os.Remove(output)
	}

	// Fallback: legacy full-IPA zsign invocation when the archive layout is
	// non-standard or a custom zsign wrapper requires -o.
	args := make([]string, 0, 6+2*len(profilePaths)+3)
	args = append(args, "-k", key, "-t", work, "-z", "6")
	for _, pPath := range profilePaths {
		args = append(args, "-m", pPath)
	}
	args = append(args, "-o", output, input)
	if runSigningTool(ctx, work, "zsign", args...) != nil {
		return signedReleaseResult{}, errors.New("iOS re-signing failed; check profiles and bundled extensions")
	}
	signed, _, err := readIPABundles(output, identifier)
	if err != nil || len(ins.bundles) != len(signed) {
		return signedReleaseResult{}, errors.New("re-signed IPA bundle check failed")
	}
	for id, prof := range signed {
		if !bytes.Equal(prof, profiles[id]) {
			return signedReleaseResult{}, fmt.Errorf("re-signed IPA did not embed the expected profile for %s", id)
		}
	}
	return signedReleaseResult{Replaced: true, MainProfile: profiles[identifier]}, nil
}

// errFastPathSecurityRejection marks explicit archive/signing security
// rejections inside the directory fast-path so they are never bypassed by the
// automatic legacy fallback.
var errFastPathSecurityRejection = errors.New("IPA contains an unsupported archive entry")

func iosResignFastZipEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("AOTA_IOS_RESIGN_FAST_ZIP"))) {
	case "0", "false", "no", "off":
		return false
	default:
		return true
	}
}
func allBundlesInsideMainApp(ins *ipaBundleInspection) bool {
	if ins == nil || ins.mainAppDir == "" {
		return false
	}
	prefix := ins.mainAppDir + "/"
	for _, bp := range ins.bundleDirs {
		if bp != ins.mainAppDir && !strings.HasPrefix(bp, prefix) {
			return false
		}
	}
	return true
}

// signIOSReleaseDirectoryFastPath extracts only the main .app bundle to disk,
// runs zsign in place (-f, without -o so zsign skips re-zipping), verifies all
// embedded profiles on disk, repacks the output IPA by raw-copying every
// unmodified ZIP entry byte-for-byte while streaming the output SHA-256, and
// runs strict post-repack ZIP integrity verification before returning.
func signIOSReleaseDirectoryFastPath(
	ctx context.Context,
	work string,
	zr *zip.Reader,
	wra *windowReaderAt,
	ins *ipaBundleInspection,
	identifier, key string,
	profilePaths []string,
	profiles map[string][]byte,
	output string,
) (signedReleaseResult, error) {
	signedRoot := filepath.Join(work, "extracted")
	scopePrefix := ins.mainAppDir + "/"
	sentinelTime := time.Now().Add(-time.Hour).Truncate(time.Second)

	if wra != nil {
		wra.bypass.Store(true)
	}
	alwaysVerify, machOs, err := extractAppBundleForSigning(ctx, zr, signedRoot, ins.mainAppDir, ins.executables, sentinelTime)
	if wra != nil {
		wra.bypass.Store(false)
	}
	if err != nil {
		return signedReleaseResult{}, err
	}

	appDir := filepath.Join(signedRoot, filepath.FromSlash(ins.mainAppDir))
	args := make([]string, 0, 5+2*len(profilePaths)+1)
	args = append(args, "-k", key, "-t", work, "-f")
	for _, pPath := range profilePaths {
		args = append(args, "-m", pPath)
	}
	args = append(args, appDir)
	if _, err := runSigningToolOutput(ctx, work, "zsign", args...); err != nil {
		if ctx.Err() != nil {
			return signedReleaseResult{}, ctx.Err()
		}
		return signedReleaseResult{}, fmt.Errorf("zsign directory mode failed: %w", err)
	}

	scan, err := scanAndVerifySignedBundle(ctx, zr, signedRoot, ins.mainAppDir, identifier, profiles, sentinelTime, alwaysVerify)
	if err != nil {
		return signedReleaseResult{}, err
	}

	shaHex, size, err := repackSignedIPAReaderWithScan(ctx, zr, signedRoot, output, scopePrefix, scan.modified, scan)
	if err != nil {
		return signedReleaseResult{}, err
	}

	signedMachOs := make(map[string]bool, len(machOs))
	for name := range machOs {
		if scan.diskEntries[name] != nil {
			signedMachOs[name] = true
		}
	}
	if err := verifyRepackedIPAIntegrity(output, ins, profiles, signedMachOs); err != nil {
		return signedReleaseResult{}, err
	}

	return signedReleaseResult{
		Replaced:    true,
		SHA256:      shaHex,
		Size:        size,
		MainProfile: profiles[identifier],
	}, nil
}

// verifyRepackedIPAIntegrity opens the repacked IPA and confirms its ZIP
// central directory is intact, every bundle embeds the expected
// embedded.mobileprovision and a non-empty _CodeSignature/CodeResources, and
// all bundle executables and signed Mach-O binaries are present and non-empty.
func verifyRepackedIPAIntegrity(
	outputPath string,
	ins *ipaBundleInspection,
	expectedProfiles map[string][]byte,
	signedMachOs map[string]bool,
) error {
	zr, err := zip.OpenReader(outputPath)
	if err != nil {
		return fmt.Errorf("repacked IPA could not be opened: %w", err)
	}
	defer zr.Close()

	entries := make(map[string]*zip.File, len(zr.File))
	bundleCount := 0
	for _, f := range zr.File {
		m := strings.TrimSuffix(f.Name, "/")
		if m == "." || m == ".." || path.Clean(m) != m || strings.HasPrefix(m, "/") ||
			strings.HasPrefix(m, "../") || strings.ContainsAny(m, "\\:\x00") ||
			strings.TrimSpace(m) != m || f.Mode()&os.ModeSymlink != 0 {
			return errFastPathSecurityRejection
		}
		if _, dup := entries[f.Name]; dup {
			return fmt.Errorf("repacked IPA contains duplicate entry %s", f.Name)
		}
		entries[f.Name] = f
		if strings.HasPrefix(f.Name, "Payload/") && path.Base(f.Name) == "Info.plist" {
			bp := path.Dir(f.Name)
			if strings.HasSuffix(bp, ".app") || strings.HasSuffix(bp, ".appex") {
				bundleCount++
			}
		}
	}
	if bundleCount != len(ins.bundleDirs) {
		return fmt.Errorf("repacked IPA bundle count = %d, want %d", bundleCount, len(ins.bundleDirs))
	}

	for id, bp := range ins.bundleDirs {
		infoEntry := entries[bp+"/Info.plist"]
		if infoEntry == nil || infoEntry.FileInfo().IsDir() || infoEntry.UncompressedSize64 == 0 {
			return fmt.Errorf("repacked IPA missing Info.plist for %s", id)
		}
		profEntry := entries[bp+"/embedded.mobileprovision"]
		if profEntry == nil || profEntry.FileInfo().IsDir() {
			return fmt.Errorf("repacked IPA missing embedded.mobileprovision for %s", id)
		}
		gotProf := readZipLimited(profEntry, 5<<20)
		if !bytes.Equal(gotProf, expectedProfiles[id]) {
			return fmt.Errorf("repacked IPA embedded.mobileprovision mismatch for %s", id)
		}
		codeResEntry := entries[bp+"/_CodeSignature/CodeResources"]
		if codeResEntry == nil || codeResEntry.FileInfo().IsDir() || codeResEntry.UncompressedSize64 == 0 {
			return fmt.Errorf("repacked IPA missing or empty _CodeSignature/CodeResources for %s", id)
		}
	}

	for exePath := range ins.executables {
		f := entries[exePath]
		if f == nil || f.FileInfo().IsDir() || f.UncompressedSize64 == 0 {
			return fmt.Errorf("repacked IPA missing or empty bundle executable %s", exePath)
		}
	}
	for machoPath := range signedMachOs {
		f := entries[machoPath]
		if f == nil || f.FileInfo().IsDir() || f.UncompressedSize64 == 0 {
			return fmt.Errorf("repacked IPA missing or empty signed Mach-O %s", machoPath)
		}
	}
	return nil
}

func isMachOMagic(b []byte) bool {
	if len(b) < 4 {
		return false
	}
	switch binary.LittleEndian.Uint32(b[:4]) {
	case 0xfeedface, // MH_MAGIC
		0xcefaedfe, // MH_CIGAM
		0xfeedfacf, // MH_MAGIC_64
		0xcffaedfe, // MH_CIGAM_64
		0xcafebabe, // FAT_MAGIC
		0xbebafeca: // FAT_CIGAM
		return true
	}
	return false
}

func isZSignMetaPath(archiveName string) bool {
	base := path.Base(archiveName)
	return base == "embedded.mobileprovision" ||
		base == "Info.plist" ||
		strings.Contains(archiveName, "/_CodeSignature/")
}

var copyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 64*1024)
		return &buf
	},
}

func extractAppBundleForSigning(
	ctx context.Context,
	zr *zip.Reader,
	signedRoot, mainAppDir string,
	executables map[string]bool,
	sentinelTime time.Time,
) (map[string]bool, map[string]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	scopePrefix := mainAppDir + "/"
	appDir := filepath.Join(signedRoot, filepath.FromSlash(mainAppDir))
	if err := os.MkdirAll(appDir, 0o700); err != nil {
		return nil, nil, errors.New("could not prepare signing workspace")
	}

	var files []*zip.File
	createdDirs := map[string]bool{appDir: true}
	ensureDir := func(dir string) error {
		if createdDirs[dir] {
			return nil
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		createdDirs[dir] = true
		return nil
	}

	for _, f := range zr.File {
		if f.Name != mainAppDir && f.Name != scopePrefix && !strings.HasPrefix(f.Name, scopePrefix) {
			continue
		}
		trimmed := strings.TrimSuffix(f.Name, "/")
		relOS := filepath.FromSlash(trimmed)
		if !filepath.IsLocal(relOS) {
			return nil, nil, errFastPathSecurityRejection
		}
		dst := filepath.Join(signedRoot, relOS)
		if strings.HasSuffix(f.Name, "/") || f.FileInfo().IsDir() {
			if err := ensureDir(dst); err != nil {
				return nil, nil, errors.New("could not extract IPA directory")
			}
			continue
		}
		if err := ensureDir(filepath.Dir(dst)); err != nil {
			return nil, nil, errors.New("could not extract IPA directory")
		}
		files = append(files, f)
	}

	isMachO := make([]bool, len(files))
	if len(files) == 0 {
		return nil, nil, nil
	}

	workers := min(runtime.GOMAXPROCS(0), 8)
	if len(files) < workers {
		workers = len(files)
	}
	if workers < 1 {
		workers = 1
	}

	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var next atomic.Int64
	var firstErr error
	var errOnce sync.Once
	setErr := func(err error) {
		errOnce.Do(func() {
			firstErr = err
			cancel()
		})
	}

	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			bufPtr := copyBufPool.Get().(*[]byte)
			defer copyBufPool.Put(bufPtr)
			buf := *bufPtr

			for {
				if wctx.Err() != nil {
					return
				}
				idx := int(next.Add(1) - 1)
				if idx >= len(files) {
					return
				}
				f := files[idx]
				dst := filepath.Join(signedRoot, filepath.FromSlash(f.Name))
				machO, err := extractZipEntryFile(f, dst, executables[f.Name], sentinelTime, buf)
				if err != nil {
					setErr(err)
					return
				}
				isMachO[idx] = machO
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	alwaysVerify := make(map[string]bool)
	machOs := make(map[string]bool)
	for i, f := range files {
		if isMachO[i] {
			machOs[f.Name] = true
		}
		if isMachO[i] || executables[f.Name] || isZSignMetaPath(f.Name) {
			alwaysVerify[f.Name] = true
		}
	}
	return alwaysVerify, machOs, nil
}

func extractZipEntryFile(f *zip.File, dst string, isExec bool, sentinelTime time.Time, buf []byte) (bool, error) {
	rc, err := f.Open()
	if err != nil {
		return false, fmt.Errorf("could not extract IPA entry %s: %w", f.Name, err)
	}
	defer rc.Close()

	mode := fs.FileMode(0o644)
	if hasUnixZipMode(f) {
		mode = (f.Mode().Perm() & 0o777) | 0o600
	} else if isExec {
		mode = 0o755
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return false, fmt.Errorf("could not write extracted IPA entry %s: %w", f.Name, err)
	}

	var head [4]byte
	headLen := 0
	for {
		n, rerr := rc.Read(buf)
		if n > 0 {
			if headLen < len(head) {
				copied := copy(head[headLen:], buf[:n])
				headLen += copied
			}
			if _, werr := out.Write(buf[:n]); werr != nil {
				_ = out.Close()
				return false, fmt.Errorf("could not write extracted IPA entry %s: %w", f.Name, werr)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			_ = out.Close()
			return false, fmt.Errorf("could not read IPA entry %s: %w", f.Name, rerr)
		}
	}
	if err := out.Close(); err != nil {
		return false, fmt.Errorf("could not close extracted IPA entry %s: %w", f.Name, err)
	}
	if err := os.Chtimes(dst, sentinelTime, sentinelTime); err != nil {
		return false, fmt.Errorf("could not timestamp extracted IPA entry %s: %w", f.Name, err)
	}
	return isMachOMagic(head[:headLen]), nil
}

func hasUnixZipMode(f *zip.File) bool {
	return f != nil && f.CreatorVersion>>8 == 3 && f.ExternalAttrs>>16 != 0
}

type repackDiskEntry struct {
	diskPath string
	dirEntry fs.DirEntry
	info     fs.FileInfo
}

func (e *repackDiskEntry) isDir() bool {
	if e.info != nil {
		return e.info.IsDir()
	}
	return e.dirEntry.IsDir()
}

func (e *repackDiskEntry) fileInfo() (fs.FileInfo, error) {
	if e.info != nil {
		return e.info, nil
	}
	info, err := e.dirEntry.Info()
	if err != nil {
		return nil, err
	}
	e.info = info
	return info, nil
}

type signedBundleScan struct {
	origByName  map[string]*zip.File
	diskEntries map[string]*repackDiskEntry
	addedNames  []string
	modified    map[string]bool
}

func buildOrigParentDirs(zr *zip.Reader) map[string]bool {
	parentDirs := make(map[string]bool, 64)
	for _, f := range zr.File {
		trimmed := strings.TrimSuffix(f.Name, "/")
		for dir := path.Dir(trimmed); dir != "." && dir != "/" && dir != ""; dir = path.Dir(dir) {
			key := dir + "/"
			if parentDirs[key] {
				break
			}
			parentDirs[key] = true
		}
	}
	return parentDirs
}

func archiveRelPath(root, rootPrefix, p string) (string, error) {
	if strings.HasPrefix(p, rootPrefix) {
		return filepath.ToSlash(p[len(rootPrefix):]), nil
	}
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(rel), nil
}

// scanAndVerifySignedBundle performs a single pass over signedRoot/mainAppDir
// to (1) verify all bundle Info.plist / executables / embedded.mobileprovision
// files on disk, (2) detect modified files (including alwaysVerify Mach-O
// files that zsign may mutate via in-place mmap), and (3) collect disk entries
// and additions for repackSignedIPAReaderWithScan.
func scanAndVerifySignedBundle(
	ctx context.Context,
	zr *zip.Reader,
	signedRoot, mainAppDir, identifier string,
	expectedProfiles map[string][]byte,
	sentinelTime time.Time,
	alwaysVerify map[string]bool,
) (*signedBundleScan, error) {
	origByName := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		origByName[f.Name] = f
	}
	var origParentDirs map[string]bool

	appDir := filepath.Join(signedRoot, filepath.FromSlash(mainAppDir))
	rootPrefix := signedRoot + string(os.PathSeparator)

	foundBundles := make(map[string][]byte, len(expectedProfiles))
	mainID := ""
	diskEntries := make(map[string]*repackDiskEntry, len(zr.File))
	modified := make(map[string]bool)
	var addedNames []string

	bufPtr := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bufPtr)
	buf := *bufPtr

	err := filepath.WalkDir(appDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		archiveName, err := archiveRelPath(signedRoot, rootPrefix, p)
		if err != nil {
			return err
		}
		if archiveName == "." || archiveName == "" {
			return nil
		}
		if d.IsDir() {
			dirName := strings.TrimSuffix(archiveName, "/") + "/"
			diskEntries[dirName] = &repackDiskEntry{diskPath: p, dirEntry: d}
			if _, exists := origByName[dirName]; !exists {
				if origParentDirs == nil {
					origParentDirs = buildOrigParentDirs(zr)
				}
				if !origParentDirs[dirName] {
					addedNames = append(addedNames, dirName)
				}
			}
			return nil
		}

		// Verify bundle metadata whenever Info.plist is encountered.
		if d.Name() == "Info.plist" {
			bp := path.Dir(archiveName)
			if strings.HasSuffix(bp, ".app") || strings.HasSuffix(bp, ".appex") {
				rawInfo, err := readFileLimited(p, 5<<20)
				if err != nil {
					return errors.New("re-signed IPA bundle check failed")
				}
				var info struct {
					ID         string `plist:"CFBundleIdentifier"`
					Executable string `plist:"CFBundleExecutable"`
				}
				if _, err := plist.Unmarshal(rawInfo, &info); err != nil ||
					info.ID == "" || info.ID == "." || info.ID == ".." || info.ID != path.Base(info.ID) || strings.ContainsAny(info.ID, "\\:\x00") {
					return errors.New("re-signed IPA bundle check failed")
				}
				bundleDiskDir := filepath.Dir(p)
				if _, dup := foundBundles[info.ID]; dup || info.Executable == "" || info.Executable != path.Base(info.Executable) {
					return errors.New("re-signed IPA bundle check failed")
				}
				exeInfo, err := os.Lstat(filepath.Join(bundleDiskDir, info.Executable))
				if err != nil || exeInfo.IsDir() {
					return errors.New("re-signed IPA bundle check failed")
				}
				if exeInfo.Mode()&os.ModeSymlink != 0 {
					return errFastPathSecurityRejection
				}
				if path.Dir(bp) == "Payload" && strings.HasSuffix(bp, ".app") {
					if mainID != "" {
						return errors.New("re-signed IPA bundle check failed")
					}
					mainID = info.ID
				}
				prof, _ := readFileLimited(filepath.Join(bundleDiskDir, "embedded.mobileprovision"), 5<<20)
				foundBundles[info.ID] = prof
			}
		}

		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errFastPathSecurityRejection
		}
		diskEntries[archiveName] = &repackDiskEntry{diskPath: p, dirEntry: d, info: info}

		orig, exists := origByName[archiveName]
		if !exists {
			addedNames = append(addedNames, archiveName)
			return nil
		}
		if info.Mode()&os.ModeSymlink != 0 || orig.Mode()&os.ModeSymlink != 0 {
			changed, err := symlinkChanged(orig, p, info)
			if err != nil {
				return err
			}
			if changed {
				modified[archiveName] = true
			}
			return nil
		}
		if uint64(info.Size()) != orig.UncompressedSize64 || !info.ModTime().Equal(sentinelTime) {
			modified[archiveName] = true
			return nil
		}
		if alwaysVerify[archiveName] {
			changed, err := fileContentDiffersFromZipEntry(orig, p, buf)
			if err != nil {
				return err
			}
			if changed {
				modified[archiveName] = true
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if mainID == "" || mainID != identifier || len(foundBundles) != len(expectedProfiles) {
		return nil, errors.New("re-signed IPA bundle check failed")
	}
	for id, prof := range foundBundles {
		if !bytes.Equal(prof, expectedProfiles[id]) {
			return nil, fmt.Errorf("re-signed IPA did not embed the expected profile for %s", id)
		}
	}
	return &signedBundleScan{
		origByName:  origByName,
		diskEntries: diskEntries,
		addedNames:  addedNames,
		modified:    modified,
	}, nil
}

func readFileLimited(filename string, limit int64) ([]byte, error) {
	f, err := os.Open(filename)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("file exceeds size limit")
	}
	return data, nil
}

func symlinkChanged(orig *zip.File, diskPath string, info fs.FileInfo) (bool, error) {
	diskSym := info.Mode()&os.ModeSymlink != 0
	origSym := orig.Mode()&os.ModeSymlink != 0
	if diskSym != origSym {
		return true, nil
	}
	target, err := os.Readlink(diskPath)
	if err != nil {
		return false, err
	}
	rc, err := orig.Open()
	if err != nil {
		return false, err
	}
	defer rc.Close()
	origTarget, err := io.ReadAll(io.LimitReader(rc, 64<<10))
	if err != nil {
		return false, err
	}
	return string(origTarget) != target, nil
}

func fileContentDiffersFromZipEntry(orig *zip.File, diskPath string, buf []byte) (bool, error) {
	f, err := os.Open(diskPath)
	if err != nil {
		return false, err
	}
	defer f.Close()

	h := crc32.NewIEEE()
	if _, err := io.CopyBuffer(h, f, buf); err != nil {
		return false, err
	}
	if h.Sum32() != orig.CRC32 {
		return true, nil
	}
	// CRC32 matched; compare exact bytes to rule out a 32-bit CRC collision.
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	rc, err := orig.Open()
	if err != nil {
		return false, err
	}
	defer rc.Close()

	origBuf := make([]byte, len(buf))
	for {
		n1, err1 := io.ReadFull(f, buf)
		if err1 != nil && err1 != io.EOF && err1 != io.ErrUnexpectedEOF {
			return false, err1
		}
		n2, err2 := io.ReadFull(rc, origBuf[:n1])
		if err2 != nil && err2 != io.EOF && err2 != io.ErrUnexpectedEOF {
			return false, err2
		}
		if n1 != n2 || !bytes.Equal(buf[:n1], origBuf[:n2]) {
			return true, nil
		}
		eof1 := err1 == io.EOF || err1 == io.ErrUnexpectedEOF
		eof2 := err2 == io.EOF || err2 == io.ErrUnexpectedEOF
		if eof1 && eof2 {
			return false, nil
		}
		if eof1 != eof2 {
			// Check whether rc is exactly at EOF right after n2 bytes.
			if eof1 {
				var probe [1]byte
				rn, rerr := rc.Read(probe[:])
				if rn == 0 && rerr == io.EOF {
					return false, nil
				}
				if rerr != nil && rerr != io.EOF {
					return false, rerr
				}
				return true, nil
			}
			return true, nil
		}
	}
}

// repackSignedIPA creates outIPA from origIPA and signedRoot:
//   - Every unmodified entry in origIPA is raw-copied byte-for-byte without
//     decompression or recompression (preserving headers, compression, Unix
//     modes, and symlinks).
//   - Every modified or newly added entry in signedRoot is written cleanly with
//     accurate Unix permissions and symlink handling.
//   - Entries removed from signedRoot are omitted from outIPA.
//   - Output SHA-256 and exact byte size are computed in a single streaming pass.
//
// When modifiedSet is nil, modifications are auto-detected by comparing disk
// entries in signedRoot against origIPA.
func repackSignedIPA(origIPA, signedRoot, outIPA string, modifiedSet map[string]bool) (string, int64, error) {
	zr, _, closeZip, err := openBufferedZipReader(origIPA)
	if err != nil {
		return "", 0, fmt.Errorf("open original IPA: %w", err)
	}
	defer closeZip()
	return repackSignedIPAReader(context.Background(), zr, signedRoot, outIPA, "", modifiedSet)
}

type writeCounter struct {
	n int64
}

func (c *writeCounter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}

var repackBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 256*1024)
		return &buf
	},
}

func inRepackScope(name, scopePrefix string) bool {
	if scopePrefix == "" {
		return true
	}
	return name == scopePrefix || name == strings.TrimSuffix(scopePrefix, "/") || strings.HasPrefix(name, scopePrefix)
}

var fastFlateWriterPool = sync.Pool{
	New: func() any {
		fw, err := flate.NewWriter(io.Discard, flate.BestSpeed)
		if err != nil {
			panic(err)
		}
		return fw
	},
}

type pooledFlateWriter struct {
	fw     *flate.Writer
	closed bool
}

func (w *pooledFlateWriter) Write(p []byte) (int, error) {
	return w.fw.Write(p)
}

func (w *pooledFlateWriter) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	err := w.fw.Close()
	w.fw.Reset(io.Discard)
	fastFlateWriterPool.Put(w.fw)
	w.fw = nil
	return err
}

func registerFastDeflateCompressor(zw *zip.Writer) {
	zw.RegisterCompressor(zip.Deflate, func(out io.Writer) (io.WriteCloser, error) {
		fw := fastFlateWriterPool.Get().(*flate.Writer)
		fw.Reset(out)
		return &pooledFlateWriter{fw: fw}, nil
	})
}

var repackBufWriterPool = sync.Pool{
	New: func() any {
		return bufio.NewWriterSize(io.Discard, 1024*1024)
	},
}

func repackSignedIPAReader(
	ctx context.Context,
	zr *zip.Reader,
	signedRoot, outIPA, scopePrefix string,
	modifiedSet map[string]bool,
) (string, int64, error) {
	return repackSignedIPAReaderWithScan(ctx, zr, signedRoot, outIPA, scopePrefix, modifiedSet, nil)
}

func repackSignedIPAReaderWithScan(
	ctx context.Context,
	zr *zip.Reader,
	signedRoot, outIPA, scopePrefix string,
	modifiedSet map[string]bool,
	scan *signedBundleScan,
) (shaHex string, size int64, retErr error) {
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}

	var origByName map[string]*zip.File
	var diskEntries map[string]*repackDiskEntry
	var addedNames []string

	if scan != nil {
		origByName = scan.origByName
		diskEntries = scan.diskEntries
		addedNames = scan.addedNames
	} else {
		origByName = make(map[string]*zip.File, len(zr.File))
		for _, f := range zr.File {
			origByName[f.Name] = f
		}
		var origParentDirs map[string]bool
		walkRoot := signedRoot
		if scopePrefix != "" {
			walkRoot = filepath.Join(signedRoot, filepath.FromSlash(strings.TrimSuffix(scopePrefix, "/")))
		}
		rootPrefix := signedRoot + string(os.PathSeparator)
		diskEntries = make(map[string]*repackDiskEntry, len(zr.File))

		err := filepath.WalkDir(walkRoot, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if p == signedRoot {
				return nil
			}
			archiveName, err := archiveRelPath(signedRoot, rootPrefix, p)
			if err != nil {
				return err
			}
			if archiveName == "." || archiveName == "" {
				return nil
			}
			if d.IsDir() {
				dirName := strings.TrimSuffix(archiveName, "/") + "/"
				diskEntries[dirName] = &repackDiskEntry{diskPath: p, dirEntry: d}
				if _, exists := origByName[dirName]; !exists {
					if origParentDirs == nil {
						origParentDirs = buildOrigParentDirs(zr)
					}
					if !origParentDirs[dirName] {
						addedNames = append(addedNames, dirName)
					}
				}
				return nil
			}
			diskEntries[archiveName] = &repackDiskEntry{diskPath: p, dirEntry: d}
			if _, exists := origByName[archiveName]; !exists {
				addedNames = append(addedNames, archiveName)
			}
			return nil
		})
		if err != nil {
			return "", 0, err
		}
	}

	bufPtr := repackBufPool.Get().(*[]byte)
	defer repackBufPool.Put(bufPtr)
	buf := *bufPtr

	if modifiedSet == nil {
		modifiedSet = make(map[string]bool)
		for name, de := range diskEntries {
			if de.isDir() {
				continue
			}
			orig, exists := origByName[name]
			if !exists {
				continue
			}
			info, err := de.fileInfo()
			if err != nil {
				return "", 0, err
			}
			if info.Mode()&os.ModeSymlink != 0 || orig.Mode()&os.ModeSymlink != 0 {
				changed, err := symlinkChanged(orig, de.diskPath, info)
				if err != nil {
					return "", 0, err
				}
				if changed {
					modifiedSet[name] = true
				}
				continue
			}
			if uint64(info.Size()) != orig.UncompressedSize64 {
				modifiedSet[name] = true
				continue
			}
			changed, err := fileContentDiffersFromZipEntry(orig, de.diskPath, buf[:64*1024])
			if err != nil {
				return "", 0, err
			}
			if changed {
				modifiedSet[name] = true
			}
		}
	}

	outFile, err := os.OpenFile(outIPA, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", 0, err
	}
	defer func() {
		if retErr != nil {
			_ = outFile.Close()
			_ = os.Remove(outIPA)
		}
	}()

	hasher := sha256.New()
	var counter writeCounter
	bw := repackBufWriterPool.Get().(*bufio.Writer)
	bw.Reset(io.MultiWriter(outFile, hasher, &counter))
	defer func() {
		bw.Reset(io.Discard)
		repackBufWriterPool.Put(bw)
	}()
	zw := zip.NewWriter(bw)
	registerFastDeflateCompressor(zw)

	for i, orig := range zr.File {
		if i&63 == 0 {
			if err := ctx.Err(); err != nil {
				return "", 0, err
			}
		}
		if !inRepackScope(orig.Name, scopePrefix) {
			if err := copyRawZipEntry(zw, orig, buf); err != nil {
				return "", 0, err
			}
			continue
		}
		de, present := diskEntries[orig.Name]
		if !present && orig.FileInfo().IsDir() && !strings.HasSuffix(orig.Name, "/") {
			de, present = diskEntries[orig.Name+"/"]
		}
		if !present {
			// Deleted during signing: omit from output IPA.
			continue
		}
		if de.isDir() || !modifiedSet[orig.Name] {
			if err := copyRawZipEntry(zw, orig, buf); err != nil {
				return "", 0, err
			}
			continue
		}
		info, err := de.fileInfo()
		if err != nil {
			return "", 0, err
		}
		if err := writeZipEntryFromDisk(zw, orig.Name, de.diskPath, info, orig, buf); err != nil {
			return "", 0, err
		}
	}

	sort.Strings(addedNames)
	for i, name := range addedNames {
		if i&63 == 0 {
			if err := ctx.Err(); err != nil {
				return "", 0, err
			}
		}
		de := diskEntries[name]
		info, err := de.fileInfo()
		if err != nil {
			return "", 0, err
		}
		if err := writeZipEntryFromDisk(zw, name, de.diskPath, info, nil, buf); err != nil {
			return "", 0, err
		}
	}

	if err := zw.Close(); err != nil {
		return "", 0, err
	}
	if err := bw.Flush(); err != nil {
		return "", 0, err
	}
	if err := outFile.Close(); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hasher.Sum(nil)), counter.n, nil
}

func copyRawZipEntry(zw *zip.Writer, f *zip.File, buf []byte) error {
	fh := f.FileHeader
	fw, err := zw.CreateRaw(&fh)
	if err != nil {
		return err
	}
	if strings.HasSuffix(fh.Name, "/") && f.CompressedSize64 == 0 {
		return nil
	}
	r, err := f.OpenRaw()
	if err != nil {
		return err
	}
	n, err := io.CopyBuffer(fw, r, buf)
	if err != nil {
		return err
	}
	if uint64(n) != f.CompressedSize64 {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func writeZipEntryFromDisk(zw *zip.Writer, archiveName, diskPath string, info fs.FileInfo, orig *zip.File, buf []byte) error {
	hdr, err := zip.FileInfoHeader(info)
	if err != nil {
		return err
	}
	if info.IsDir() {
		hdr.Name = strings.TrimSuffix(archiveName, "/") + "/"
		hdr.Method = zip.Store
		perm := info.Mode().Perm()
		if perm == 0 {
			perm = 0o755
		}
		hdr.SetMode(os.ModeDir | perm)
		_, err = zw.CreateHeader(hdr)
		return err
	}

	hdr.Name = archiveName
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(diskPath)
		if err != nil {
			return err
		}
		hdr.Method = zip.Store
		perm := info.Mode().Perm()
		if perm == 0 {
			perm = 0o777
		}
		hdr.SetMode(os.ModeSymlink | perm)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		_, err = io.WriteString(w, target)
		return err
	}

	if orig != nil && orig.Mode()&os.ModeSymlink == 0 && !orig.FileInfo().IsDir() && hasUnixZipMode(orig) {
		hdr.SetMode(orig.Mode().Perm() | (info.Mode().Perm() & 0o111))
	} else {
		perm := info.Mode().Perm()
		if perm == 0 {
			perm = 0o644
		}
		hdr.SetMode(perm)
	}

	switch {
	case info.Size() == 0:
		hdr.Method = zip.Store
	case orig != nil && orig.Method == zip.Store:
		hdr.Method = zip.Store
	default:
		hdr.Method = zip.Deflate
	}

	w, err := zw.CreateHeader(hdr)
	if err != nil {
		return err
	}
	f, err := os.Open(diskPath)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.CopyBuffer(w, f, buf)
	return err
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

type ipaBundleInspection struct {
	bundles     map[string][]byte
	bundleDirs  map[string]string
	executables map[string]bool
	mainID      string
	mainAppDir  string
}

func readIPABundles(filename, identifier string) (map[string][]byte, string, error) {
	zr, err := zip.OpenReader(filename)
	if err != nil {
		return nil, "", errors.New("could not open IPA")
	}
	defer zr.Close()
	ins, err := inspectIPABundles(&zr.Reader, identifier)
	if err != nil {
		return nil, "", err
	}
	return ins.bundles, ins.mainID, nil
}

func inspectIPABundles(zr *zip.Reader, identifier string) (*ipaBundleInspection, error) {
	files := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		m := strings.TrimSuffix(f.Name, "/")
		if m == "." || m == ".." || path.Clean(m) != m || strings.HasPrefix(m, "/") ||
			strings.HasPrefix(m, "../") || strings.ContainsAny(m, "\\:\x00") ||
			strings.TrimSpace(m) != m || f.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("IPA contains an unsupported archive entry")
		}
		if _, exists := files[f.Name]; exists {
			return nil, errors.New("IPA contains duplicate archive entries")
		}
		files[f.Name] = f
	}
	ins := &ipaBundleInspection{
		bundles:     make(map[string][]byte),
		bundleDirs:  make(map[string]string),
		executables: make(map[string]bool),
	}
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
			return nil, errors.New("IPA contains invalid bundle metadata")
		}
		exePath := bp + "/" + info.Executable
		if _, dup := ins.bundles[info.ID]; dup || info.Executable == "" || info.Executable != path.Base(info.Executable) || files[exePath] == nil {
			return nil, errors.New("IPA contains invalid or duplicate app bundles")
		}
		if path.Dir(bp) == "Payload" && strings.HasSuffix(bp, ".app") {
			if ins.mainID != "" {
				return nil, errors.New("IPA contains multiple main app bundles")
			}
			ins.mainID = info.ID
			ins.mainAppDir = bp
		}
		ins.bundles[info.ID] = readZipLimited(files[bp+"/embedded.mobileprovision"], 5<<20)
		ins.bundleDirs[info.ID] = bp
		ins.executables[exePath] = true
	}
	if ins.mainID == "" || (identifier != "" && ins.mainID != identifier) {
		return nil, errors.New("IPA bundle identifier does not match the signing policy")
	}
	if identifier == "" && !signingIdentifier.MatchString(ins.mainID) {
		return nil, errors.New("IPA bundle identifier is invalid")
	}
	return ins, nil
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

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if rem := b.max - b.buf.Len(); rem > 0 {
		if len(p) > rem {
			b.buf.Write(p[:rem])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func runSigningToolOutput(ctx context.Context, work, tool string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, tool, args...)
	cmd.Dir = work
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + work, "TMPDIR=" + work, "LANG=C.UTF-8"}
	cmd.WaitDelay = 2 * time.Second
	out := &limitedBuffer{max: 8192}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return out.buf.String(), ctx.Err()
		}
		log.Printf("[signing] %s failed: %v", tool, err)
		return out.buf.String(), err
	}
	return out.buf.String(), nil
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
