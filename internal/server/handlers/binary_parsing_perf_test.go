package handlers

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"howett.net/plist"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

// --- Synthetic Assets.car (BOM) builder ---

type testCarRendition struct {
	ident    uint16
	scale    uint16
	name     string
	w, h     int
	pixFmt   string // "BGRA" or " 8AG"
	compType uint32 // 0=uncompressed, 2=gzip
	opaque   bool
	celmV3   bool // emit KCBC chunked v3 layout
	pixels   []byte
}

type testCarFacet struct {
	name  string
	ident uint16
}

func makeSolidBGRAPixels(w, h int, b, g, r, a byte) []byte {
	pix := make([]byte, w*h*4)
	for i := 0; i < len(pix); i += 4 {
		pix[i], pix[i+1], pix[i+2], pix[i+3] = b, g, r, a
	}
	return pix
}

func makeNoisyBGRAPixels(w, h int) []byte {
	pix := make([]byte, w*h*4)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			off := (y*w + x) * 4
			a := byte(200 + ((x + y) % 56))
			r := byte((uint32((x*37+y*17)&0xff) * uint32(a)) / 255)
			g := byte((uint32((x*13+y*53)&0xff) * uint32(a)) / 255)
			b := byte((uint32((x*29+y*41)&0xff) * uint32(a)) / 255)
			pix[off], pix[off+1], pix[off+2], pix[off+3] = b, g, r, a
		}
	}
	return pix
}

func makeTestCSIBlock(r testCarRendition) []byte {
	pixFmt := r.pixFmt
	if pixFmt == "" {
		pixFmt = "BGRA"
	}
	payload := r.pixels
	if payload == nil {
		if pixFmt == " 8AG" {
			payload = make([]byte, r.w*r.h*2)
			for i := 0; i < len(payload); i += 2 {
				payload[i], payload[i+1] = 180, 255
			}
		} else {
			payload = makeSolidBGRAPixels(r.w, r.h, 200, 120, 40, 255)
		}
	}

	compressChunk := func(raw []byte) []byte {
		if r.compType == 2 {
			var z bytes.Buffer
			gw := gzip.NewWriter(&z)
			_, _ = gw.Write(raw)
			_ = gw.Close()
			return z.Bytes()
		}
		return raw
	}

	var celm bytes.Buffer
	celm.WriteString("MLEC")
	if r.celmV3 {
		_ = binary.Write(&celm, binary.LittleEndian, uint32(3))
		_ = binary.Write(&celm, binary.LittleEndian, r.compType)
		// Split into 2 KCBC chunks (even if large > 65535 bytes!)
		half := len(payload) / 2
		chunks := [][]byte{compressChunk(payload[:half]), compressChunk(payload[half:])}
		_ = binary.Write(&celm, binary.LittleEndian, uint32(len(chunks)))
		for _, ch := range chunks {
			celm.WriteString("KCBC")
			var pad [12]byte
			celm.Write(pad[:])
			_ = binary.Write(&celm, binary.LittleEndian, uint32(len(ch)))
			celm.Write(ch)
		}
	} else {
		comp := compressChunk(payload)
		_ = binary.Write(&celm, binary.LittleEndian, uint32(2))
		_ = binary.Write(&celm, binary.LittleEndian, r.compType)
		_ = binary.Write(&celm, binary.LittleEndian, uint32(len(comp)))
		celm.Write(comp)
	}

	var hdr [184]byte
	copy(hdr[0:4], "ISTC")
	binary.LittleEndian.PutUint32(hdr[4:8], 1)
	if r.opaque {
		binary.LittleEndian.PutUint32(hdr[8:12], 1<<3)
	}
	binary.LittleEndian.PutUint32(hdr[12:16], uint32(r.w))
	binary.LittleEndian.PutUint32(hdr[16:20], uint32(r.h))
	binary.LittleEndian.PutUint32(hdr[20:24], uint32(max(1, int(r.scale)))*100)
	copy(hdr[24:28], pixFmt)
	binary.LittleEndian.PutUint32(hdr[28:32], 1)
	copy(hdr[40:168], r.name)
	binary.LittleEndian.PutUint32(hdr[168:172], 0)
	binary.LittleEndian.PutUint32(hdr[180:184], uint32(celm.Len()))

	out := make([]byte, 0, 184+celm.Len())
	out = append(out, hdr[:]...)
	out = append(out, celm.Bytes()...)
	return out
}

// buildTestAssetsCar builds a valid BOM/Assets.car file. If maxLeafEntries > 0
// and len(entries) > maxLeafEntries, it builds a multi-leaf B-Tree linked via
// tree.Forward/tree.Backward (mirroring large Xcode Assets.car files).
func buildTestAssetsCar(facets []testCarFacet, renditions []testCarRendition, maxLeafEntries int) []byte {
	type blk struct {
		data []byte
	}
	blocks := []blk{{data: nil}} // index 0 is null block
	addBlock := func(b []byte) uint32 {
		idx := uint32(len(blocks))
		blocks = append(blocks, blk{data: b})
		return idx
	}

	type kvPair struct {
		kIdx, vIdx uint32
	}
	buildTree := func(pairs []kvPair) uint32 {
		chunkSize := len(pairs)
		if maxLeafEntries > 0 && chunkSize > maxLeafEntries {
			chunkSize = maxLeafEntries
		}
		if chunkSize == 0 {
			chunkSize = 1
		}
		var leafChunks [][]kvPair
		for i := 0; i < len(pairs); i += chunkSize {
			end := min(len(pairs), i+chunkSize)
			leafChunks = append(leafChunks, pairs[i:end])
		}
		if len(leafChunks) == 0 {
			leafChunks = [][]kvPair{{}}
		}

		// Reserve block indices for leaves first so we can wire Forward/Backward.
		leafIndices := make([]uint32, len(leafChunks))
		for i := range leafChunks {
			leafIndices[i] = addBlock(nil)
		}
		for i, ch := range leafChunks {
			var buf bytes.Buffer
			_ = binary.Write(&buf, binary.BigEndian, uint16(1)) // isLeaf
			_ = binary.Write(&buf, binary.BigEndian, uint16(len(ch)))
			var fwd, bwd uint32
			if i+1 < len(leafIndices) {
				fwd = leafIndices[i+1]
			}
			if i > 0 {
				bwd = leafIndices[i-1]
			}
			_ = binary.Write(&buf, binary.BigEndian, fwd)
			_ = binary.Write(&buf, binary.BigEndian, bwd)
			for _, kv := range ch {
				_ = binary.Write(&buf, binary.BigEndian, kv.vIdx)
				_ = binary.Write(&buf, binary.BigEndian, kv.kIdx)
			}
			blocks[leafIndices[i]].data = buf.Bytes()
		}

		rootIdx := leafIndices[0]
		if len(leafIndices) > 1 {
			var branch bytes.Buffer
			_ = binary.Write(&branch, binary.BigEndian, uint16(0)) // isLeaf = 0
			_ = binary.Write(&branch, binary.BigEndian, uint16(len(leafIndices)))
			_ = binary.Write(&branch, binary.BigEndian, uint32(0))
			_ = binary.Write(&branch, binary.BigEndian, uint32(0))
			for i, lIdx := range leafIndices {
				var kIdx uint32
				if len(leafChunks[i]) > 0 {
					kIdx = leafChunks[i][0].kIdx
				}
				_ = binary.Write(&branch, binary.BigEndian, lIdx)
				_ = binary.Write(&branch, binary.BigEndian, kIdx)
			}
			rootIdx = addBlock(branch.Bytes())
		}

		var entry bytes.Buffer
		entry.WriteString("tree")
		_ = binary.Write(&entry, binary.BigEndian, uint32(1))
		_ = binary.Write(&entry, binary.BigEndian, rootIdx)
		_ = binary.Write(&entry, binary.BigEndian, uint32(4096))
		_ = binary.Write(&entry, binary.BigEndian, uint32(len(pairs)))
		entry.WriteByte(0)
		return addBlock(entry.Bytes())
	}

	// KEYFORMAT block: [Identifier(17), Scale(12)]
	var kf bytes.Buffer
	kf.WriteString("tfmk")
	_ = binary.Write(&kf, binary.LittleEndian, uint32(0))
	_ = binary.Write(&kf, binary.LittleEndian, uint32(2))
	_ = binary.Write(&kf, binary.LittleEndian, uint32(17))
	_ = binary.Write(&kf, binary.LittleEndian, uint32(12))
	kfIdx := addBlock(kf.Bytes())

	// FACETKEYS tree
	facetPairs := make([]kvPair, 0, len(facets))
	for _, f := range facets {
		var val bytes.Buffer
		_ = binary.Write(&val, binary.LittleEndian, uint16(0))  // hotspot.X
		_ = binary.Write(&val, binary.LittleEndian, uint16(0))  // hotspot.Y
		_ = binary.Write(&val, binary.LittleEndian, uint16(1))  // numAttrs
		_ = binary.Write(&val, binary.LittleEndian, uint16(17)) // attrIdentifier
		_ = binary.Write(&val, binary.LittleEndian, f.ident)
		facetPairs = append(facetPairs, kvPair{
			kIdx: addBlock([]byte(f.name)),
			vIdx: addBlock(val.Bytes()),
		})
	}
	facetTreeIdx := buildTree(facetPairs)

	// RENDITIONS tree
	rendPairs := make([]kvPair, 0, len(renditions))
	for _, r := range renditions {
		var key [4]byte
		binary.LittleEndian.PutUint16(key[0:2], r.ident)
		binary.LittleEndian.PutUint16(key[2:4], r.scale)
		rendPairs = append(rendPairs, kvPair{
			kIdx: addBlock(key[:]),
			vIdx: addBlock(makeTestCSIBlock(r)),
		})
	}
	rendTreeIdx := buildTree(rendPairs)

	// Assemble final BOM binary: 512-byte header + block data + index table + vars
	var out bytes.Buffer
	var hdr [512]byte
	out.Write(hdr[:]) // placeholder

	type ptr struct{ addr, length uint32 }
	ptrs := make([]ptr, len(blocks))
	for i := 1; i < len(blocks); i++ {
		ptrs[i] = ptr{addr: uint32(out.Len()), length: uint32(len(blocks[i].data))}
		out.Write(blocks[i].data)
	}

	indexOffset := uint32(out.Len())
	_ = binary.Write(&out, binary.BigEndian, uint32(len(ptrs)))
	for _, p := range ptrs {
		_ = binary.Write(&out, binary.BigEndian, p.addr)
		_ = binary.Write(&out, binary.BigEndian, p.length)
	}
	indexLength := uint32(out.Len()) - indexOffset

	varsOffset := uint32(out.Len())
	type bomVar struct {
		idx  uint32
		name string
	}
	vars := []bomVar{
		{kfIdx, "KEYFORMAT"},
		{facetTreeIdx, "FACETKEYS"},
		{rendTreeIdx, "RENDITIONS"},
	}
	_ = binary.Write(&out, binary.BigEndian, uint32(len(vars)))
	for _, v := range vars {
		_ = binary.Write(&out, binary.BigEndian, v.idx)
		out.WriteByte(byte(len(v.name)))
		out.WriteString(v.name)
	}
	varsLength := uint32(out.Len()) - varsOffset

	raw := out.Bytes()
	copy(raw[0:8], "BOMStore")
	binary.BigEndian.PutUint32(raw[8:12], 1)
	binary.BigEndian.PutUint32(raw[12:16], uint32(len(blocks)-1))
	binary.BigEndian.PutUint32(raw[16:20], indexOffset)
	binary.BigEndian.PutUint32(raw[20:24], indexLength)
	binary.BigEndian.PutUint32(raw[24:28], varsOffset)
	binary.BigEndian.PutUint32(raw[28:32], varsLength)
	return raw
}

// --- Synthetic Apple CgBI PNG builder ---

func makeTestCgBIPNG(w, h int, colorType byte, multiIDAT bool) []byte {
	bpp := 4
	if colorType == 2 {
		bpp = 3
	}
	rowLen := w * bpp
	rawRows := make([][]byte, h)
	for y := 0; y < h; y++ {
		row := make([]byte, rowLen)
		for x := 0; x < w; x++ {
			a := byte(255)
			if colorType == 6 {
				a = byte(64 + ((x*3 + y*5) % 192))
			}
			r := byte((uint32((x*37+y*17)&0xff) * uint32(a)) / 255)
			g := byte((uint32((x*13+y*53)&0xff) * uint32(a)) / 255)
			b := byte((uint32((x*29+y*41)&0xff) * uint32(a)) / 255)
			off := x * bpp
			if colorType == 6 {
				row[off], row[off+1], row[off+2], row[off+3] = b, g, r, a
			} else {
				row[off], row[off+1], row[off+2] = b, g, r
			}
		}
		rawRows[y] = row
	}

	// Apply all 5 PNG filter types (0..4) across scanlines so every filter is exercised.
	paethPred := func(a, b, c byte) byte {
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

	var raw bytes.Buffer
	raw.Grow(h * (1 + rowLen))
	zeroRow := make([]byte, rowLen)
	for y := 0; y < h; y++ {
		cur := rawRows[y]
		prev := zeroRow
		if y > 0 {
			prev = rawRows[y-1]
		}
		f := byte(y % 5)
		raw.WriteByte(f)
		for i := 0; i < rowLen; i++ {
			var a, b, c byte
			b = prev[i]
			if i >= bpp {
				a = cur[i-bpp]
				c = prev[i-bpp]
			}
			var val byte
			switch f {
			case 0:
				val = cur[i]
			case 1:
				val = cur[i] - a
			case 2:
				val = cur[i] - b
			case 3:
				val = cur[i] - byte((int(a)+int(b))>>1)
			case 4:
				val = cur[i] - paethPred(a, b, c)
			}
			raw.WriteByte(val)
		}
	}

	var deflated bytes.Buffer
	fw, _ := flate.NewWriter(&deflated, flate.DefaultCompression)
	_, _ = fw.Write(raw.Bytes())
	_ = fw.Close()

	var out bytes.Buffer
	out.WriteString(pngSignature)
	writeChunk := func(typ string, data []byte) {
		var hdr [8]byte
		binary.BigEndian.PutUint32(hdr[0:4], uint32(len(data)))
		copy(hdr[4:8], typ)
		out.Write(hdr[:])
		out.Write(data)
		crc := crc32.NewIEEE()
		_, _ = crc.Write(hdr[4:8])
		_, _ = crc.Write(data)
		_ = binary.Write(&out, binary.BigEndian, crc.Sum32())
	}

	writeChunk("CgBI", []byte{0x50, 0x00, 0x20, 0x06})
	var ihdr [13]byte
	binary.BigEndian.PutUint32(ihdr[0:4], uint32(w))
	binary.BigEndian.PutUint32(ihdr[4:8], uint32(h))
	ihdr[8] = 8
	ihdr[9] = colorType
	writeChunk("IHDR", ihdr[:])
	if multiIDAT && deflated.Len() > 16 {
		b := deflated.Bytes()
		mid := len(b) / 2
		writeChunk("IDAT", b[:mid])
		writeChunk("IDAT", b[mid:])
	} else {
		writeChunk("IDAT", deflated.Bytes())
	}
	writeChunk("IEND", nil)
	return out.Bytes()
}

// --- Synthetic macOS .icns builder ---

func makeNoisyPNGBytes(w, h int) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8((x*37 + y*17) ^ (x >> 1)),
				G: uint8((x*13 + y*53) ^ (y >> 1)),
				B: uint8((x*29 + y*41) & 0xff),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func makeTestICNS(dims ...int) []byte {
	tagFor := func(dim int) string {
		switch dim {
		case 128:
			return "ic07"
		case 256:
			return "ic08"
		case 512:
			return "ic09"
		case 1024:
			return "ic10"
		default:
			return "icp6"
		}
	}
	var body bytes.Buffer
	for _, d := range dims {
		p := makeNoisyPNGBytes(d, d)
		body.WriteString(tagFor(d))
		_ = binary.Write(&body, binary.BigEndian, uint32(8+len(p)))
		body.Write(p)
	}
	var out bytes.Buffer
	out.WriteString("icns")
	_ = binary.Write(&out, binary.BigEndian, uint32(8+body.Len()))
	out.Write(body.Bytes())
	return out.Bytes()
}

// --- Synthetic binary AndroidManifest.xml + 3.5MB resources.arsc builder ---

func buildUTF8StringPoolChunk(strs []string) []byte {
	var data bytes.Buffer
	offsets := make([]uint32, len(strs))
	for i, s := range strs {
		offsets[i] = uint32(data.Len())
		n := len(s)
		// UTF-8 string pool encodes charLen then byteLen (1-byte if <128, 2-byte if >=128)
		writeLen := func(v int) {
			if v < 0x80 {
				data.WriteByte(byte(v))
			} else {
				data.WriteByte(byte(0x80 | (v >> 8)))
				data.WriteByte(byte(v & 0xff))
			}
		}
		writeLen(n)
		writeLen(n)
		data.WriteString(s)
		data.WriteByte(0)
	}
	for data.Len()%4 != 0 {
		data.WriteByte(0)
	}

	const headerSize = 28
	stringsStart := uint32(headerSize + len(strs)*4)
	totalSize := stringsStart + uint32(data.Len())

	var out bytes.Buffer
	_ = binary.Write(&out, binary.LittleEndian, uint16(0x0001)) // RES_STRING_POOL_TYPE
	_ = binary.Write(&out, binary.LittleEndian, uint16(headerSize))
	_ = binary.Write(&out, binary.LittleEndian, totalSize)
	_ = binary.Write(&out, binary.LittleEndian, uint32(len(strs)))  // stringCount
	_ = binary.Write(&out, binary.LittleEndian, uint32(0))          // styleCount
	_ = binary.Write(&out, binary.LittleEndian, uint32(0x00000100)) // UTF-8 flag
	_ = binary.Write(&out, binary.LittleEndian, stringsStart)
	_ = binary.Write(&out, binary.LittleEndian, uint32(0)) // stylesStart
	for _, off := range offsets {
		_ = binary.Write(&out, binary.LittleEndian, off)
	}
	out.Write(data.Bytes())
	return out.Bytes()
}

// buildLargeResourcesARSC builds a valid ~3.5MB resources.arsc parseable by apkparser.ParseResourceTable.
func buildLargeResourcesARSC(targetBytes int) []byte {
	const itemLen = 128
	count := max(100, targetBytes/(itemLen+8))
	strs := make([]string, count)
	payload := string(bytes.Repeat([]byte("a"), itemLen-12))
	for i := range strs {
		strs[i] = fmt.Sprintf("res_%06d_%s", i, payload)
	}
	sp := buildUTF8StringPoolChunk(strs)
	const tableHeader = 12
	total := uint32(tableHeader + len(sp))
	var out bytes.Buffer
	out.Grow(int(total))
	_ = binary.Write(&out, binary.LittleEndian, uint16(0x0002)) // RES_TABLE_TYPE
	_ = binary.Write(&out, binary.LittleEndian, uint16(tableHeader))
	_ = binary.Write(&out, binary.LittleEndian, total)
	_ = binary.Write(&out, binary.LittleEndian, uint32(0)) // packageCount=0 (global string pool still parsed!)
	out.Write(sp)
	return out.Bytes()
}

// buildMinimalBinaryManifest builds a minimal binary AndroidManifest.xml parseable by apkparser.ParseXml.
func buildMinimalBinaryManifest(pkg, verName, appName, iconRef string, verCode uint32) []byte {
	// String indices:
	// 0: "http://schemas.android.com/apk/res/android"
	// 1: "android"
	// 2: "manifest"
	// 3: "package"
	// 4: pkg
	// 5: "versionName"
	// 6: verName
	// 7: "versionCode"
	// 8: "application"
	// 9: "label"
	// 10: appName
	// 11: "icon"
	// 12: iconRef
	strs := []string{
		"http://schemas.android.com/apk/res/android",
		"android",
		"manifest",
		"package",
		pkg,
		"versionName",
		verName,
		"versionCode",
		"application",
		"label",
		appName,
		"icon",
		iconRef,
	}
	sp := buildUTF8StringPoolChunk(strs)

	const noIdx = uint32(0xffffffff)
	writeAttr := func(buf *bytes.Buffer, nsIdx, nameIdx, rawIdx uint32, typ byte, data uint32) {
		_ = binary.Write(buf, binary.LittleEndian, nsIdx)
		_ = binary.Write(buf, binary.LittleEndian, nameIdx)
		_ = binary.Write(buf, binary.LittleEndian, rawIdx)
		_ = binary.Write(buf, binary.LittleEndian, uint16(8)) // ResValue.Size
		buf.WriteByte(0)                                      // Res0
		buf.WriteByte(typ)                                    // Type
		_ = binary.Write(buf, binary.LittleEndian, data)
	}
	writeStartTag := func(buf *bytes.Buffer, nameIdx uint32, attrs func(*bytes.Buffer), attrCount uint16) {
		var body bytes.Buffer
		_ = binary.Write(&body, binary.LittleEndian, noIdx)      // namespaceIdx
		_ = binary.Write(&body, binary.LittleEndian, nameIdx)    // nameIdx
		_ = binary.Write(&body, binary.LittleEndian, uint16(20)) // attrStart
		_ = binary.Write(&body, binary.LittleEndian, uint16(20)) // attrSize
		_ = binary.Write(&body, binary.LittleEndian, attrCount)
		_ = binary.Write(&body, binary.LittleEndian, uint16(0)) // idIndex
		_ = binary.Write(&body, binary.LittleEndian, uint16(0)) // classIndex
		_ = binary.Write(&body, binary.LittleEndian, uint16(0)) // styleIndex
		attrs(&body)
		const hdrLen = 16
		_ = binary.Write(buf, binary.LittleEndian, uint16(0x0102)) // chunkXmlTagStart
		_ = binary.Write(buf, binary.LittleEndian, uint16(hdrLen))
		_ = binary.Write(buf, binary.LittleEndian, uint32(hdrLen+body.Len()))
		_ = binary.Write(buf, binary.LittleEndian, uint32(1)) // lineNumber
		_ = binary.Write(buf, binary.LittleEndian, noIdx)     // comment
		buf.Write(body.Bytes())
	}
	writeEndTag := func(buf *bytes.Buffer, nameIdx uint32) {
		const hdrLen = 16
		_ = binary.Write(buf, binary.LittleEndian, uint16(0x0103)) // chunkXmlTagEnd
		_ = binary.Write(buf, binary.LittleEndian, uint16(hdrLen))
		_ = binary.Write(buf, binary.LittleEndian, uint32(hdrLen+8))
		_ = binary.Write(buf, binary.LittleEndian, uint32(1))
		_ = binary.Write(buf, binary.LittleEndian, noIdx)
		_ = binary.Write(buf, binary.LittleEndian, noIdx)
		_ = binary.Write(buf, binary.LittleEndian, nameIdx)
	}

	var chunks bytes.Buffer
	chunks.Write(sp)

	// <manifest package="..." android:versionName="..." android:versionCode="...">
	writeStartTag(&chunks, 2, func(b *bytes.Buffer) {
		writeAttr(b, noIdx, 3, 4, 0x03, 4)
		writeAttr(b, 0, 5, 6, 0x03, 6)
		writeAttr(b, 0, 7, noIdx, 0x10, verCode)
	}, 3)

	// <application android:label="..." android:icon="...">
	appAttrs := uint16(1)
	if iconRef != "" {
		appAttrs = 2
	}
	writeStartTag(&chunks, 8, func(b *bytes.Buffer) {
		writeAttr(b, 0, 9, 10, 0x03, 10)
		if iconRef != "" {
			writeAttr(b, 0, 11, 12, 0x03, 12)
		}
	}, appAttrs)
	writeEndTag(&chunks, 8)
	writeEndTag(&chunks, 2)

	var out bytes.Buffer
	_ = binary.Write(&out, binary.LittleEndian, uint16(0x0003)) // chunkAxmlFile
	_ = binary.Write(&out, binary.LittleEndian, uint16(8))
	_ = binary.Write(&out, binary.LittleEndian, uint32(8+chunks.Len()))
	out.Write(chunks.Bytes())
	return out.Bytes()
}

// --- Benchmarks ---

func BenchmarkAssetsCarMiss200NonIcon(b *testing.B) {
	facets := make([]testCarFacet, 200)
	rends := make([]testCarRendition, 200)
	pix := makeNoisyBGRAPixels(128, 128)
	for i := 0; i < 200; i++ {
		name := fmt.Sprintf("img_%03d", i)
		facets[i] = testCarFacet{name: name, ident: uint16(i + 1)}
		rends[i] = testCarRendition{
			ident: uint16(i + 1), scale: 2, name: name + "@2x.png",
			w: 128, h: 128, compType: 2, pixels: pix,
		}
	}
	carBytes := buildTestAssetsCar(facets, rends, 0)
	var zb bytes.Buffer
	zw := zip.NewWriter(&zb)
	fw, _ := zw.Create("Payload/Demo.app/Assets.car")
	_, _ = fw.Write(carBytes)
	_ = zw.Close()
	zr, _ := zip.NewReader(bytes.NewReader(zb.Bytes()), int64(zb.Len()))
	idx := indexZipFiles(zr.File)
	info := ipaInfoPlist{
		IconName: "MissingIcon",
		Icons: ipaIconGroup{Primary: struct {
			Name  string   `plist:"CFBundleIconName"`
			Files []string `plist:"CFBundleIconFiles"`
		}{Name: "PrimaryMissing", Files: []string{"CustomIconA", "CustomIconB"}}},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := extractIPAIconFromAssetsCar(idx, "Payload/Demo.app", info); got != "" {
			b.Fatalf("expected miss, got len=%d", len(got))
		}
	}
}

func BenchmarkAssetsCarHit450NonIcon6Icons(b *testing.B) {
	facets := make([]testCarFacet, 0, 451)
	rends := make([]testCarRendition, 0, 456)
	smallPix := makeNoisyBGRAPixels(64, 64)
	for i := 0; i < 450; i++ {
		name := fmt.Sprintf("asset_%03d", i)
		facets = append(facets, testCarFacet{name: name, ident: uint16(i + 1)})
		rends = append(rends, testCarRendition{
			ident: uint16(i + 1), scale: 2, name: name + "@2x.png",
			w: 64, h: 64, compType: 2, pixels: smallPix,
		})
	}
	const appIconID = 500
	facets = append(facets, testCarFacet{name: "AppIcon", ident: appIconID})
	for _, dim := range []int{40, 60, 80, 120, 180, 1024} {
		rends = append(rends, testCarRendition{
			ident: appIconID, scale: 2, name: fmt.Sprintf("AppIcon%dx%d.png", dim, dim),
			w: dim, h: dim, compType: 2, celmV3: dim == 1024, pixels: makeNoisyBGRAPixels(dim, dim),
		})
	}
	carBytes := buildTestAssetsCar(facets, rends, 0)
	names := []string{"AppIcon", "App-Icon", "AppIcon60x60", "AppIcon76x76", "AppIcon83.5x83.5"}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		img := decodeAssetsCarHighResIcon(carBytes, names)
		if img == nil || img.Bounds().Dx() != 1024 {
			b.Fatalf("expected 1024x1024 AppIcon, got %v", img)
		}
	}
}

func BenchmarkDecodeCgBI1024(b *testing.B) {
	cgbi := makeTestCgBIPNG(1024, 1024, 6, false)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		img := decodeCgBI(cgbi)
		if img == nil || img.Bounds().Dx() != 1024 {
			b.Fatalf("expected 1024x1024 image, got %v", img)
		}
	}
}

func BenchmarkExtractIPAIcon10CgBI(b *testing.B) {
	dims := []int{40, 58, 60, 76, 80, 87, 120, 152, 180, 1024}
	var zb bytes.Buffer
	zw := zip.NewWriter(&zb)
	for _, d := range dims {
		fw, _ := zw.Create(fmt.Sprintf("Payload/Demo.app/AppIcon%dx%d.png", d, d))
		_, _ = fw.Write(makeTestCgBIPNG(d, d, 6, false))
	}
	_ = zw.Close()
	zr, _ := zip.NewReader(bytes.NewReader(zb.Bytes()), int64(zb.Len()))
	idx := indexZipFiles(zr.File)
	info := ipaInfoPlist{}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got := extractIPAIcon(zr, idx, "Payload/Demo.app", info)
		if got == "" {
			b.Fatal("expected non-empty icon")
		}
	}
}

func BenchmarkICNSPNGToNormalize(b *testing.B) {
	icns := makeTestICNS(128, 256, 512, 1024)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		raw := icnsPNG(icns)
		if raw == nil {
			b.Fatal("icnsPNG returned nil")
		}
		out, w, h, ok := normalizeRasterIconPNG(raw)
		if !ok || w != 256 || h != 256 || len(out) == 0 {
			b.Fatalf("normalizeRasterIconPNG failed: ok=%v %dx%d len=%d", ok, w, h, len(out))
		}
	}
}

func BenchmarkParseAPKFromPath100MB(b *testing.B) {
	dir := b.TempDir()
	apkPath := filepath.Join(dir, "harsh-100mb.apk")
	f, err := os.Create(apkPath)
	if err != nil {
		b.Fatalf("create apk: %v", err)
	}
	zw := zip.NewWriter(f)
	mw, _ := zw.Create("AndroidManifest.xml")
	_, _ = mw.Write(buildMinimalBinaryManifest("com.bench.harsh", "2.5.0", "HarshApp", "res/ic.png", 250))
	rw, _ := zw.CreateHeader(&zip.FileHeader{Name: "resources.arsc", Method: zip.Store})
	_, _ = rw.Write(buildLargeResourcesARSC(3500 * 1024))
	// Winning launcher icon at shortened path
	iw, _ := zw.Create("res/ic.png")
	_, _ = iw.Write(makeNoisyPNGBytes(512, 512))
	// 500 short-named res/*.png assets (aapt2 --shorten-resource-paths)
	tinyPNG := makeNoisyPNGBytes(32, 32)
	for i := 0; i < 500; i++ {
		pw, _ := zw.Create(fmt.Sprintf("res/a%03d.png", i))
		_, _ = pw.Write(tinyPNG)
	}
	// 100MB stored native library payload
	chunk := make([]byte, 4<<20)
	for i := range chunk {
		chunk[i] = byte((i*31 + 7) & 0xff)
	}
	bw, _ := zw.CreateHeader(&zip.FileHeader{Name: "lib/arm64-v8a/libapp.so", Method: zip.Store})
	for k := 0; k < 25; k++ {
		_, _ = bw.Write(chunk)
	}
	_ = zw.Close()
	_ = f.Close()
	st, _ := os.Stat(apkPath)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := parseAPKFromPath(apkPath, "harsh-100mb.apk", st.Size())
		if err != nil || res["package_name"] != "com.bench.harsh" || res["icon_base64"] == "" {
			b.Fatalf("parseAPKFromPath failed: err=%v pkg=%v hasIcon=%v", err, res["package_name"], res["icon_base64"] != "")
		}
	}
}

func BenchmarkBestSquareIconCandidate500ShortPNGs(b *testing.B) {
	var zb bytes.Buffer
	zw := zip.NewWriter(&zb)
	tiny := makeNoisyPNGBytes(32, 32)
	for i := 0; i < 499; i++ {
		pw, _ := zw.Create(fmt.Sprintf("res/s%03d.png", i))
		_, _ = pw.Write(tiny)
	}
	iconW, _ := zw.Create("res/z_icon.png")
	_, _ = iconW.Write(makeNoisyPNGBytes(512, 512))
	_ = zw.Close()
	zr, _ := zip.NewReader(bytes.NewReader(zb.Bytes()), int64(zb.Len()))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cand := bestSquareIconCandidate(zr.File, reAPKRootImg, true)
		if cand == nil || cand.Name != "res/z_icon.png" {
			b.Fatalf("expected res/z_icon.png, got %v", cand)
		}
	}
}

func BenchmarkScaleImageToFit768(b *testing.B) {
	src := image.NewNRGBA(image.Rect(0, 0, 512, 512))
	for y := 0; y < 512; y++ {
		for x := 0; x < 512; x++ {
			src.SetNRGBA(x, y, color.NRGBA{R: uint8(x), G: uint8(y), B: 180, A: 255})
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dst := scaleImageToFit(src, 768)
		if dst.Bounds().Dx() != 768 || dst.Bounds().Dy() != 768 {
			b.Fatalf("unexpected bounds: %v", dst.Bounds())
		}
	}
}

func BenchmarkSmartUpload100MBIPAWithReceipt(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	cwd, err := os.Getwd()
	if err != nil {
		b.Fatal(err)
	}
	workDir := b.TempDir()
	if err := os.Chdir(workDir); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = os.Chdir(cwd) })

	db := openBenchDB(b)
	cfg := config.Default()
	prod := store.Product{ID: "prd_u100", Slug: "u100", Name: "U100", Published: true}
	variant := store.Variant{ID: "var_u100", ProductID: prod.ID, Platform: "ios", Identifier: "com.bench.u100", Published: true}
	_ = db.Create(&prod).Error
	_ = db.Create(&variant).Error

	// Build 100MB IPA with 1024x1024 CgBI icon once in setup.
	var ipaBuf bytes.Buffer
	zw := zip.NewWriter(&ipaBuf)
	plistBytes, _ := plist.Marshal(map[string]any{
		"CFBundleDisplayName":        "U100",
		"CFBundleIdentifier":         "com.bench.u100",
		"CFBundleShortVersionString": "1.0.0",
		"CFBundleVersion":            "100",
		"MinimumOSVersion":           "16.0",
		"CFBundleIcons": map[string]any{
			"CFBundlePrimaryIcon": map[string]any{"CFBundleIconFiles": []string{"AppIcon60x60"}},
		},
	}, plist.XMLFormat)
	pw, _ := zw.Create("Payload/U100.app/Info.plist")
	_, _ = pw.Write(plistBytes)
	iw, _ := zw.Create("Payload/U100.app/AppIcon60x60@3x.png")
	_, _ = iw.Write(makeTestCgBIPNG(1024, 1024, 6, false))
	blobChunk := make([]byte, 4<<20)
	for i := range blobChunk {
		blobChunk[i] = byte((i*17 + 23) & 0xff)
	}
	bw, _ := zw.CreateHeader(&zip.FileHeader{Name: "Payload/U100.app/U100", Method: zip.Store})
	for k := 0; k < 25; k++ {
		_, _ = bw.Write(blobChunk)
	}
	_ = zw.Close()
	ipaBytes := ipaBuf.Bytes()
	sum := sha256.Sum256(ipaBytes)
	shaHex := hex.EncodeToString(sum[:])

	// Pre-build multipart body with a fixed-width request_key token we patch in-place per iter.
	const keyPlaceholder = "req_00000000"
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	_ = mw.WriteField("variant_id", variant.ID)
	_ = mw.WriteField("request_key", keyPlaceholder)
	_ = mw.WriteField("source_sha256", shaHex)
	fw, _ := mw.CreateFormFile("app_file", "u100.ipa")
	_, _ = fw.Write(ipaBytes)
	_ = mw.Close()
	bodyTemplate := mp.Bytes()
	contentType := mw.FormDataContentType()
	keyOff := bytes.Index(bodyTemplate, []byte(keyPlaceholder))
	if keyOff < 0 {
		b.Fatal("placeholder not found")
	}

	handler := SmartUpload(db, cfg)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		// Patch unique request_key in-place (0 allocs) and clean previous upload dir.
		copy(bodyTemplate[keyOff:keyOff+len(keyPlaceholder)], fmt.Sprintf("req_%08d", i))
		_ = os.RemoveAll("uploads")
		req := httptest.NewRequest(http.MethodPost, "/smart-upload", bytes.NewReader(bodyTemplate))
		req.Header.Set("Content-Type", contentType)
		rr := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rr)
		c.Request = req
		b.StartTimer()

		handler(c)

		b.StopTimer()
		if rr.Code != http.StatusCreated {
			b.Fatalf("iter %d: status=%d body=%s", i, rr.Code, rr.Body.String())
		}
	}
}

func BenchmarkParseAppInfo100MBAPK(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	var apkBuf bytes.Buffer
	zw := zip.NewWriter(&apkBuf)
	mw, _ := zw.Create("AndroidManifest.xml")
	_, _ = mw.Write(buildMinimalBinaryManifest("com.bench.parse", "2.5.0", "ParseApp", "res/ic.png", 250))
	rw, _ := zw.CreateHeader(&zip.FileHeader{Name: "resources.arsc", Method: zip.Store})
	_, _ = rw.Write(buildLargeResourcesARSC(3500 * 1024))
	iw, _ := zw.Create("res/ic.png")
	_, _ = iw.Write(makeNoisyPNGBytes(512, 512))
	chunk := make([]byte, 4<<20)
	for i := range chunk {
		chunk[i] = byte((i*13 + 5) & 0xff)
	}
	bw, _ := zw.CreateHeader(&zip.FileHeader{Name: "lib/arm64-v8a/libapp.so", Method: zip.Store})
	for k := 0; k < 25; k++ {
		_, _ = bw.Write(chunk)
	}
	_ = zw.Close()

	var mp bytes.Buffer
	mpw := multipart.NewWriter(&mp)
	fw, _ := mpw.CreateFormFile("app_file", "parse-100mb.apk")
	_, _ = fw.Write(apkBuf.Bytes())
	_ = mpw.Close()
	body := mp.Bytes()
	ct := mpw.FormDataContentType()
	handler := ParseAppInfo()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		req := httptest.NewRequest(http.MethodPost, "/admin/api/parse-app", bytes.NewReader(body))
		req.Header.Set("Content-Type", ct)
		rr := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rr)
		c.Request = req
		b.StartTimer()

		handler(c)

		b.StopTimer()
		if rr.Code != http.StatusOK {
			b.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
	}
}

func BenchmarkAssetsCarMiss200NonIconDirect(b *testing.B) {
	facets := make([]testCarFacet, 200)
	rends := make([]testCarRendition, 200)
	pix := makeNoisyBGRAPixels(128, 128)
	for i := 0; i < 200; i++ {
		name := fmt.Sprintf("img_%03d", i)
		facets[i] = testCarFacet{name: name, ident: uint16(i + 1)}
		rends[i] = testCarRendition{
			ident: uint16(i + 1), scale: 2, name: name + "@2x.png",
			w: 128, h: 128, compType: 2, pixels: pix,
		}
	}
	carBytes := buildTestAssetsCar(facets, rends, 32)
	names := []string{"MissingIcon", "PrimaryMissing", "CustomIconA", "CustomIconB", "AppIcon", "App-Icon", "AppIcon60x60", "AppIcon76x76"}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if img := decodeAssetsCarHighResIcon(carBytes, names); img != nil {
			b.Fatalf("expected nil, got %v", img)
		}
	}
}

// --- Unit & Parity Tests ---

func TestAssetsCarMultiLeafBTreeAndGA8AndCycleGuard(t *testing.T) {
	// 1. Multi-leaf B-Tree: 200 non-icon assets spread across 10 leaves (maxLeafEntries=20);
	// AppIcon lives on leaf 11 reached only by following tree.Forward!
	facets := make([]testCarFacet, 0, 201)
	rends := make([]testCarRendition, 0, 204)
	dummyPix := makeSolidBGRAPixels(32, 32, 10, 20, 30, 255)
	for i := 0; i < 200; i++ {
		name := fmt.Sprintf("asset_%03d", i)
		facets = append(facets, testCarFacet{name: name, ident: uint16(i + 1)})
		rends = append(rends, testCarRendition{
			ident: uint16(i + 1), scale: 2, name: name + ".png",
			w: 32, h: 32, compType: 0, pixels: dummyPix,
		})
	}
	const appIconID = 900
	facets = append(facets, testCarFacet{name: "AppIcon", ident: appIconID})
	rends = append(rends,
		testCarRendition{ident: appIconID, scale: 1, name: "AppIcon60x60.png", w: 60, h: 60, compType: 2, pixels: makeSolidBGRAPixels(60, 60, 0, 0, 255, 255)},
		testCarRendition{ident: appIconID, scale: 3, name: "AppIcon180x180.png", w: 180, h: 180, compType: 2, pixels: makeSolidBGRAPixels(180, 180, 0, 255, 0, 255)},
		testCarRendition{ident: appIconID, scale: 1, name: "AppIcon1024x1024.png", w: 1024, h: 1024, compType: 2, celmV3: true, pixels: makeSolidBGRAPixels(1024, 1024, 210, 140, 50, 255)},
	)
	carBytes := buildTestAssetsCar(facets, rends, 20)

	img := decodeAssetsCarHighResIcon(carBytes, []string{"AppIcon"})
	if img == nil {
		t.Fatal("expected multi-leaf BOM scan to locate AppIcon on leaf 11")
	}
	if img.Bounds().Dx() != 1024 || img.Bounds().Dy() != 1024 {
		t.Fatalf("expected 1024x1024 winning rendition, got %v", img.Bounds())
	}
	nrgba, ok := img.(*image.NRGBA)
	if !ok {
		t.Fatalf("expected *image.NRGBA, got %T", img)
	}
	px := nrgba.NRGBAAt(10, 10)
	if px != (color.NRGBA{R: 50, G: 140, B: 210, A: 255}) {
		t.Fatalf("unexpected decoded pixel: got %+v, want {50 140 210 255}", px)
	}

	// 2. Non-BGRA (GA8) pixel format decoded cleanly in the same single pass.
	ga8Car := buildTestAssetsCar(
		[]testCarFacet{{name: "AppIcon", ident: 42}},
		[]testCarRendition{{ident: 42, scale: 2, name: "AppIcon.png", w: 64, h: 64, pixFmt: " 8AG", compType: 0}},
		0,
	)
	gaImg := decodeAssetsCarHighResIcon(ga8Car, []string{"AppIcon"})
	if gaImg == nil || gaImg.Bounds().Dx() != 64 {
		t.Fatalf("expected 64x64 GA8 icon, got %v", gaImg)
	}

	// 3. Adversarial cyclic tree.Forward pointer must terminate cleanly.
	cyclic := bytes.Clone(carBytes)
	// Locate RENDITIONS leaf nodes and introduce a forward cycle pointing leaf 0 -> leaf 0.
	arc, ok := parseBOMArchive(cyclic)
	if !ok {
		t.Fatal("parseBOMArchive failed")
	}
	entry, _ := arc.block(arc.renditionsIdx)
	rootIdx := binary.BigEndian.Uint32(entry[8:12])
	root, _ := arc.block(rootIdx)
	firstLeafIdx := binary.BigEndian.Uint32(root[12:16])
	leafOff := int(arc.indexOffset) + 4 + int(firstLeafIdx)*8
	leafAddr := binary.BigEndian.Uint32(cyclic[leafOff : leafOff+4])
	binary.BigEndian.PutUint32(cyclic[leafAddr+4:leafAddr+8], firstLeafIdx) // self-loop!
	// Must terminate promptly without panic or infinite loop.
	_ = decodeAssetsCarHighResIcon(cyclic, []string{"MissingIcon"})
}

// legacyDecodeCgBI is the exact pre-optimization CgBI decoder preserved here
// exclusively to prove pixel-for-pixel equality of the direct streaming decoder.
func legacyDecodeCgBI(b []byte) image.Image {
	var out, idat bytes.Buffer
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
	limit := int64(0)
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
			if n < 8 {
				return nil
			}
			w, h := int64(binary.BigEndian.Uint32(data)), int64(binary.BigEndian.Uint32(data[4:]))
			if w <= 0 || h <= 0 || w > maxIconDim || h > maxIconDim {
				return nil
			}
			limit = (w*8 + 1) * h
			chunk(typ, data)
		case "IDAT":
			idat.Write(data)
		case "IEND":
			raw, err := io.ReadAll(io.LimitReader(flate.NewReader(&idat), limit+1))
			if err != nil || int64(len(raw)) > limit {
				return nil
			}
			var z bytes.Buffer
			zw := zlib.NewWriter(&z)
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

func TestDecodeCgBIPixelForPixelParity(t *testing.T) {
	cases := []struct {
		name      string
		w, h      int
		colorType byte
		multiIDAT bool
	}{
		{"rgba_odd_dims", 17, 19, 6, false},
		{"rgba_128_multi_idat", 128, 128, 6, true},
		{"rgba_1024", 1024, 1024, 6, false},
		{"rgb_odd_dims", 23, 29, 2, false},
		{"rgb_128_multi_idat", 128, 128, 2, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := makeTestCgBIPNG(tc.w, tc.h, tc.colorType, tc.multiIDAT)
			want := legacyDecodeCgBI(raw)
			got := decodeCgBI(raw)
			if want == nil || got == nil {
				t.Fatalf("nil decode: want=%v got=%v", want != nil, got != nil)
			}
			wantRGBA, okW := want.(*image.RGBA)
			gotRGBA, okG := got.(*image.RGBA)
			if !okW || !okG {
				t.Fatalf("expected *image.RGBA, got want=%T got=%T", want, got)
			}
			if wantRGBA.Rect != gotRGBA.Rect || !bytes.Equal(wantRGBA.Pix, gotRGBA.Pix) {
				t.Fatalf("pixel mismatch for %s", tc.name)
			}
		})
	}

	// Exotic RGB with tRNS chunk must fall back to zlib.NoCompression + png.Decode and match pixel-for-pixel.
	t.Run("rgb_with_trns_fallback", func(t *testing.T) {
		base := makeTestCgBIPNG(32, 32, 2, false)
		// Insert a 6-byte tRNS chunk right after IHDR.
		ihdrEnd := len(pngSignature) + (12 + 4) + (12 + 13)
		var trns bytes.Buffer
		var hdr [8]byte
		binary.BigEndian.PutUint32(hdr[0:4], 6)
		copy(hdr[4:8], "tRNS")
		trnsPayload := []byte{0, 10, 0, 20, 0, 30}
		trns.Write(hdr[:])
		trns.Write(trnsPayload)
		crc := crc32.NewIEEE()
		_, _ = crc.Write(hdr[4:8])
		_, _ = crc.Write(trnsPayload)
		_ = binary.Write(&trns, binary.BigEndian, crc.Sum32())

		withTRNS := make([]byte, 0, len(base)+trns.Len())
		withTRNS = append(withTRNS, base[:ihdrEnd]...)
		withTRNS = append(withTRNS, trns.Bytes()...)
		withTRNS = append(withTRNS, base[ihdrEnd:]...)

		want := legacyDecodeCgBI(withTRNS).(*image.RGBA)
		got := decodeCgBI(withTRNS).(*image.RGBA)
		if !bytes.Equal(want.Pix, got.Pix) {
			t.Fatal("tRNS fallback pixel mismatch")
		}
	})

	// Truncated / invalid filter inputs must return nil safely.
	if decodeCgBI([]byte("not a png")) != nil {
		t.Fatal("expected nil for invalid bytes")
	}
	valid := makeTestCgBIPNG(16, 16, 6, false)
	if decodeCgBI(valid[:len(valid)-20]) != nil {
		t.Fatal("expected nil for truncated CgBI")
	}
}

func TestExtractIPAIconPreFilterAndCorruptTopFallback(t *testing.T) {
	// Corrupt 1024x1024 CgBI (valid 64-byte IHDR, corrupt IDAT) + valid 180x180 CgBI.
	corrupt1024 := makeTestCgBIPNG(1024, 1024, 6, false)
	// Corrupt the middle of the IDAT stream while keeping the first 64 bytes (CgBI + IHDR) valid.
	corrupt1024[len(corrupt1024)-30] ^= 0xff
	corrupt1024[len(corrupt1024)-29] ^= 0xff
	valid180 := makeTestCgBIPNG(180, 180, 6, false)

	var zb bytes.Buffer
	zw := zip.NewWriter(&zb)
	w1, _ := zw.Create("Payload/Demo.app/AppIcon1024.png")
	_, _ = w1.Write(corrupt1024)
	w2, _ := zw.Create("Payload/Demo.app/AppIcon180.png")
	_, _ = w2.Write(valid180)
	_ = zw.Close()
	zr, _ := zip.NewReader(bytes.NewReader(zb.Bytes()), int64(zb.Len()))

	got := extractIPAIcon(zr, indexZipFiles(zr.File), "Payload/Demo.app", ipaInfoPlist{})
	if got == "" {
		t.Fatal("expected fallback to valid 180x180 icon when 1024x1024 IDAT is corrupt")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(got, "data:image/png;base64,"))
	if err != nil {
		t.Fatalf("decode base64: %v", err)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width != 180 || cfg.Height != 180 {
		t.Fatalf("expected 180x180 fallback icon, got %+v err=%v", cfg, err)
	}
}

func TestICNSPNGSelectionAndCorruptionFallback(t *testing.T) {
	// 1. 128/256/512/1024 -> prefers native 256x256 (ic08) without downscaling 1024.
	icns := makeTestICNS(128, 256, 512, 1024)
	got := icnsPNG(icns)
	cfg, _, err := image.DecodeConfig(bytes.NewReader(got))
	if err != nil || cfg.Width != 256 || cfg.Height != 256 {
		t.Fatalf("expected 256x256 ic08, got %+v err=%v", cfg, err)
	}

	// 2. Only < 256px frames (64, 128) -> falls back to largest (128x128).
	small := makeTestICNS(64, 128)
	gotSmall := icnsPNG(small)
	cfgS, _, err := image.DecodeConfig(bytes.NewReader(gotSmall))
	if err != nil || cfgS.Width != 128 || cfgS.Height != 128 {
		t.Fatalf("expected 128x128 fallback, got %+v err=%v", cfgS, err)
	}

	// 3. Only > 256px frames (512, 1024) -> picks 512 and normalizes once to 256x256.
	largeOnly := makeTestICNS(512, 1024)
	gotLarge := icnsPNG(largeOnly)
	cfgL, _, err := image.DecodeConfig(bytes.NewReader(gotLarge))
	if err != nil || cfgL.Width != 256 || cfgL.Height != 256 {
		t.Fatalf("expected normalized 256x256 from 512 frame, got %+v err=%v", cfgL, err)
	}

	// 4. Bit-flipped CRC in 256x256 frame -> rejects corrupt 256 and falls back to 512 -> 256.
	corrupt := bytes.Clone(icns)
	pos := 8
	for pos+8 <= len(corrupt) {
		tag := string(corrupt[pos : pos+4])
		sz := int(binary.BigEndian.Uint32(corrupt[pos+4 : pos+8]))
		if tag == "ic08" && sz > 40 {
			corrupt[pos+sz-10] ^= 0xff // corrupt payload byte so CRC fails
			break
		}
		pos += sz
	}
	gotFallback := icnsPNG(corrupt)
	cfgF, _, err := image.DecodeConfig(bytes.NewReader(gotFallback))
	if err != nil || cfgF.Width != 256 || cfgF.Height != 256 {
		t.Fatalf("expected CRC-corrupt ic08 to fall back to ic09->256, got %+v err=%v", cfgF, err)
	}
}

func TestDMGIconUsesFiltered7zzListingAndFallback(t *testing.T) {
	icon256 := makeNoisyPNGBytes(256, 256)
	plistBytes, _ := plist.Marshal(map[string]any{"CFBundleIconFile": "AppIcon.png"}, plist.XMLFormat)

	// Write fixture files for the mock 7zz script.
	binDir := t.TempDir()
	plistPath := filepath.Join(binDir, "Info.plist")
	iconPath := filepath.Join(binDir, "AppIcon.png")
	_ = os.WriteFile(plistPath, plistBytes, 0o644)
	_ = os.WriteFile(iconPath, icon256, 0o644)

	// Case 1: filtered 7zz listing succeeds even when unfiltered output would exceed 4MB cap.
	mock7zz := filepath.Join(binDir, "7zz")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "l" ]; then
  for a in "$@"; do
    if [ "$a" = "-i!*.app/Contents/Info.plist" ]; then
      printf "Path = HugeElectron.app/Contents/Info.plist\n"
      exit 0
    fi
  done
  # Unfiltered listing simulates >5MB output exceeding 4MB cap
  dd if=/dev/zero bs=1048576 count=5 2>/dev/null | tr '\0' 'A'
  exit 0
fi
if [ "$1" = "x" ]; then
  for a in "$@"; do
    case "$a" in
      *Info.plist) cat %q; exit 0 ;;
      *AppIcon.png) cat %q; exit 0 ;;
    esac
  done
fi
exit 1
`, plistPath, iconPath)
	if err := os.WriteFile(mock7zz, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	got := dmgIcon(context.Background(), filepath.Join(binDir, "huge.dmg"))
	if !bytes.Equal(got, icon256) {
		t.Fatalf("expected filtered 7zz listing to extract 256px icon, got len=%d want=%d", len(got), len(icon256))
	}

	// Case 2: filtered listing returns nothing -> falls back to unfiltered listing cleanly.
	fallbackScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "l" ]; then
  for a in "$@"; do
    if [ "$a" = "-i!*.app/Contents/Info.plist" ]; then
      exit 0
    fi
  done
  printf "Path = OddCase.app/Contents/info.plist\n"
  exit 0
fi
if [ "$1" = "x" ]; then
  for a in "$@"; do
    case "$a" in
      *info.plist) cat %q; exit 0 ;;
      *AppIcon.png) cat %q; exit 0 ;;
    esac
  done
fi
exit 1
`, plistPath, iconPath)
	if err := os.WriteFile(mock7zz, []byte(fallbackScript), 0o755); err != nil {
		t.Fatal(err)
	}

	gotFallback := dmgIcon(context.Background(), filepath.Join(binDir, "odd.dmg"))
	if !bytes.Equal(gotFallback, icon256) {
		t.Fatalf("expected unfiltered 7zz fallback to extract icon, got len=%d", len(gotFallback))
	}
}

func TestScaleImageToFitIdentityEarlyReturn(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 256, 256))
	allocs := testing.AllocsPerRun(50, func() {
		got := scaleImageToFit(src, 256)
		if got != src {
			t.Fatal("expected exact same image returned without copying")
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs on identity scaleImageToFit, got %v", allocs)
	}
}

func TestRecordReleaseReleasesWriteMuBeforeS3IconUpload(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withUploadWorkdir(t)
	db := openHandlerTestDB(t)

	putStarted := make(chan struct{})
	releasePut := make(chan struct{})
	s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/icon.png") {
			close(putStarted)
			<-releasePut
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer s3Srv.Close()

	_ = db.Model(&store.SystemSettings{}).Where("id = ?", "default").Updates(map[string]any{
		"storage_type":  "s3",
		"s3_endpoint":   s3Srv.URL,
		"s3_bucket":     "icons-bucket",
		"s3_access_key": "ak",
		"s3_secret_key": "sk",
	}).Error

	v := seedVariant(t, db, "ios", "com.example.lock")
	rel := store.Release{ID: "rel_lock01", VariantID: v.ID, Version: "1.0.0", Build: 1, StoragePath: "s3://uploads/a/b/c/app.ipa"}
	p := uploadParams{
		VariantID: v.ID, ProductID: v.ProductID, Platform: "ios",
		Identifier: v.Identifier, Version: "1.0.0", Build: 1,
	}
	icon := makeNoisyPNGBytes(128, 128)

	done := make(chan error, 1)
	go func() {
		done <- recordRelease(db, p, &rel, nil, icon, "127.0.0.1", "test", nil)
	}()

	select {
	case <-putStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for S3 icon upload to start")
	}

	// While writeProductIcon is blocked inside the S3 PUT, dc.writeMu MUST NOT be held!
	dc := cacheFor(db)
	if !dc.writeMu.TryLock() {
		close(releasePut)
		t.Fatal("dc.writeMu is still held during S3 icon upload")
	}
	dc.writeMu.Unlock()

	close(releasePut)
	if err := <-done; err != nil {
		t.Fatalf("recordRelease failed: %v", err)
	}
	var prod store.Product
	if err := db.Where("id = ?", v.ProductID).First(&prod).Error; err != nil {
		t.Fatal(err)
	}
	if prod.IconPath != "s3://uploads/"+v.ProductID+"/icon.png" {
		t.Fatalf("expected S3 icon_path to be persisted, got %q", prod.IconPath)
	}
}

func TestSmartUploadIPAWithReceiptAndParseAppInfoAPK(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withUploadWorkdir(t)
	db := openHandlerTestDB(t)
	cfg := config.Default()

	// 1. SmartUpload IPA with request_key + source_sha256 + 1024x1024 CgBI icon.
	v := seedVariant(t, db, "ios", "com.example.smartipa")
	ipa := makeTestIPA(t, map[string]any{
		"CFBundleDisplayName":        "SmartIPA",
		"CFBundleIdentifier":         "com.example.smartipa",
		"CFBundleShortVersionString": "3.1.4",
		"CFBundleVersion":            "314",
		"MinimumOSVersion":           "16.0",
		"CFBundleIcons": map[string]any{
			"CFBundlePrimaryIcon": map[string]any{"CFBundleIconFiles": []string{"AppIcon60x60"}},
		},
	}, map[string][]byte{
		"AppIcon60x60@3x.png": makeTestCgBIPNG(1024, 1024, 6, false),
	})
	sum := sha256.Sum256(ipa)
	shaHex := hex.EncodeToString(sum[:])

	fields := map[string]string{
		"variant_id":    v.ID,
		"request_key":   "smart-ipa-1",
		"source_sha256": shaHex,
	}
	rr := serveTest(SmartUpload(db, cfg), makeMultipartRequest(t, "/smart-upload", fields, "smart.ipa", ipa), nil)
	if rr.Code != http.StatusCreated {
		t.Fatalf("SmartUpload IPA: status=%d body=%s", rr.Code, rr.Body.String())
	}
	relID, replayed := responseRelease(t, rr)
	if relID == "" || replayed {
		t.Fatalf("expected fresh release, got id=%q replayed=%v", relID, replayed)
	}
	var rel store.Release
	if err := db.Where("id = ?", relID).First(&rel).Error; err != nil {
		t.Fatal(err)
	}
	if rel.SHA256 != shaHex || rel.SizeBytes != int64(len(ipa)) || rel.Version != "3.1.4" || rel.Build != 314 {
		t.Fatalf("unexpected persisted release: sha=%s size=%d ver=%s build=%d", rel.SHA256, rel.SizeBytes, rel.Version, rel.Build)
	}
	var prod store.Product
	if err := db.Where("id = ?", v.ProductID).First(&prod).Error; err != nil {
		t.Fatal(err)
	}
	iconBytes, err := os.ReadFile(prod.IconPath)
	if err != nil {
		t.Fatalf("read stored product icon: %v", err)
	}
	icfg, _, err := image.DecodeConfig(bytes.NewReader(iconBytes))
	if err != nil || icfg.Width != maxProductIconDim || icfg.Height != maxProductIconDim {
		t.Fatalf("expected stored 256x256 icon, got %+v err=%v", icfg, err)
	}

	// Retry with same request_key replays the recorded release.
	rr2 := serveTest(SmartUpload(db, cfg), makeMultipartRequest(t, "/smart-upload", fields, "smart.ipa", ipa), nil)
	if id2, rep2 := responseRelease(t, rr2); rr2.Code != http.StatusOK || id2 != relID || !rep2 {
		t.Fatalf("expected replay of %s, got status=%d id=%s replayed=%v", relID, rr2.Code, id2, rep2)
	}

	// 2. ParseAppInfo directly on multipart APK (no temp-file copy).
	var apkBuf bytes.Buffer
	zw := zip.NewWriter(&apkBuf)
	mw, _ := zw.Create("AndroidManifest.xml")
	_, _ = mw.Write(buildMinimalBinaryManifest("com.example.directapk", "4.2.0", "DirectAPK", "res/ic.png", 42))
	iw, _ := zw.Create("res/ic.png")
	_, _ = iw.Write(makeNoisyPNGBytes(512, 512))
	_ = zw.Close()

	apkRR := serveTest(ParseAppInfo(), makeMultipartRequest(t, "/admin/api/parse-app", nil, "direct.apk", apkBuf.Bytes()), nil)
	if apkRR.Code != http.StatusOK {
		t.Fatalf("ParseAppInfo APK: status=%d body=%s", apkRR.Code, apkRR.Body.String())
	}
	payload := decodeJSON(t, apkRR)
	data, _ := payload["data"].(map[string]any)
	if data["package_name"] != "com.example.directapk" || data["version_name"] != "4.2.0" {
		t.Fatalf("unexpected ParseAppInfo APK data: %+v", data)
	}
	iconB64, _ := data["icon_base64"].(string)
	rawIcon, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(iconB64, "data:image/png;base64,"))
	if err != nil {
		t.Fatalf("decode APK icon_base64: %v", err)
	}
	acfg, _, err := image.DecodeConfig(bytes.NewReader(rawIcon))
	if err != nil || acfg.Width != maxProductIconDim || acfg.Height != maxProductIconDim {
		t.Fatalf("expected normalized 256x256 APK icon, got %+v err=%v", acfg, err)
	}
}
