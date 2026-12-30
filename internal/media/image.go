package media

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/image/webp"

	"starcomfyctl/internal/apperr"
)

const (
	HardMaxImageBytes  int64 = 20 * 1024 * 1024 // 20 MiB
	HardMaxImagePixels int64 = 25_000_000       // 25M pixels
	MaxTextBytes       int   = 64 * 1024        // 64 KiB
)

// ValidatedImage holds verified metadata and raw bytes for an input reference image.
type ValidatedImage struct {
	RealPath    string
	Format      string // "png", "jpeg", "webp"
	Width       int
	Height      int
	Orientation int
	SHA256      string
	Raw         []byte
}

// DetectImageFormat identifies PNG, JPEG, or WebP strictly from file magic bytes.
func DetectImageFormat(data []byte) string {
	if len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		return "png"
	}
	if len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff {
		return "jpeg"
	}
	if len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")) {
		return "webp"
	}
	return ""
}

// LoadAndValidateImage resolves, checks boundaries, enforces byte & pixel limits before full decode,
// decodes the image stream to catch corruption, and computes its SHA-256 content digest.
func LoadAndValidateImage(workspace string, inputRoots []string, rawPath string, maxBytes, maxPixels int64) (*ValidatedImage, error) {
	if maxBytes <= 0 || maxBytes > HardMaxImageBytes {
		maxBytes = HardMaxImageBytes
	}
	if maxPixels <= 0 || maxPixels > HardMaxImagePixels {
		maxPixels = HardMaxImagePixels
	}

	realPath, info, err := ResolveInputFile(workspace, inputRoots, rawPath, apperr.CodeInvalidImage)
	if err != nil {
		return nil, err
	}
	if info.Size() <= 0 || info.Size() > maxBytes {
		return nil, apperr.New(apperr.CodeInvalidImage, "图片文件为空或超出大小限制。")
	}

	f, err := os.Open(realPath)
	if err != nil {
		return nil, apperr.New(apperr.CodeInvalidImage, "无法打开图片文件。").WithCause(err)
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, apperr.New(apperr.CodeInvalidImage, "读取图片文件失败。").WithCause(err)
	}
	if int64(len(raw)) == 0 || int64(len(raw)) > maxBytes {
		return nil, apperr.New(apperr.CodeInvalidImage, "图片大小超出允许范围。")
	}

	format := DetectImageFormat(raw)
	if format == "" {
		return nil, apperr.New(apperr.CodeInvalidImage, "图片内容格式不受支持，仅允许 PNG、JPEG、WebP。")
	}

	// Step 1: Read dimensions BEFORE full pixel decoding to prevent decompression bombs.
	var cfg image.Config
	switch format {
	case "png":
		cfg, err = png.DecodeConfig(bytes.NewReader(raw))
	case "jpeg":
		cfg, err = jpeg.DecodeConfig(bytes.NewReader(raw))
	case "webp":
		cfg, err = webp.DecodeConfig(bytes.NewReader(raw))
	}
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, apperr.New(apperr.CodeInvalidImage, "无法解析图片尺寸或文件头损坏。").WithCause(err)
	}
	if int64(cfg.Width)*int64(cfg.Height) > maxPixels {
		return nil, apperr.New(apperr.CodeInvalidImage, "图片总像素超出 2500 万上限。")
	}

	// Step 2: Full decode to verify integrity.
	switch format {
	case "png":
		_, err = png.Decode(bytes.NewReader(raw))
	case "jpeg":
		_, err = jpeg.Decode(bytes.NewReader(raw))
	case "webp":
		_, err = webp.Decode(bytes.NewReader(raw))
	}
	if err != nil {
		return nil, apperr.New(apperr.CodeInvalidImage, "图片数据损坏或无法完整解码。").WithCause(err)
	}

	sum := sha256.Sum256(raw)
	return &ValidatedImage{
		RealPath:    realPath,
		Format:      format,
		Width:       cfg.Width,
		Height:      cfg.Height,
		Orientation: ExtractEXIFOrientation(format, raw),
		SHA256:      hex.EncodeToString(sum[:]),
		Raw:         raw,
	}, nil
}

// EncodeNormalizedRGBPNG decodes a validated image, applies EXIF orientation transpose (1..8),
// converts pixels to opaque 24-bit RGB, and encodes as PNG (required by Drive inbox protocol).
func EncodeNormalizedRGBPNG(v *ValidatedImage) ([]byte, error) {
	var src image.Image
	var err error
	switch v.Format {
	case "png":
		src, err = png.Decode(bytes.NewReader(v.Raw))
	case "jpeg":
		src, err = jpeg.Decode(bytes.NewReader(v.Raw))
	case "webp":
		src, err = webp.Decode(bytes.NewReader(v.Raw))
	default:
		return nil, apperr.New(apperr.CodeInvalidImage, "未知图片格式。")
	}
	if err != nil {
		return nil, apperr.New(apperr.CodeInvalidImage, "解码图片失败。").WithCause(err)
	}

	rgb := transposeToOpaqueRGB(src, v.Orientation)
	var buf bytes.Buffer
	if err := png.Encode(&buf, rgb); err != nil {
		return nil, apperr.New(apperr.CodeInternalError, "编码 RGB PNG 失败。").WithCause(err)
	}
	return buf.Bytes(), nil
}

func transposeToOpaqueRGB(src image.Image, orientation int) *image.RGBA {
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	dstW, dstH := srcW, srcH
	if orientation >= 5 && orientation <= 8 {
		dstW, dstH = srcH, srcW
	}

	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	for dy := 0; dy < dstH; dy++ {
		for dx := 0; dx < dstW; dx++ {
			var sx, sy int
			switch orientation {
			case 2: // Flip horizontal
				sx, sy = srcW-1-dx, dy
			case 3: // Rotate 180
				sx, sy = srcW-1-dx, srcH-1-dy
			case 4: // Flip vertical
				sx, sy = dx, srcH-1-dy
			case 5: // Transpose
				sx, sy = dy, dx
			case 6: // Rotate 90 CW (270 CCW)
				sx, sy = dy, srcH-1-dx
			case 7: // Transverse
				sx, sy = srcW-1-dy, srcH-1-dx
			case 8: // Rotate 270 CW (90 CCW)
				sx, sy = srcW-1-dy, dx
			default: // 1 or unknown
				sx, sy = dx, dy
			}
			c := color.NRGBAModel.Convert(src.At(b.Min.X+sx, b.Min.Y+sy)).(color.NRGBA)
			dst.SetRGBA(dx, dy, color.RGBA{R: c.R, G: c.G, B: c.B, A: 255})
		}
	}
	return dst
}

// ExtractEXIFOrientation parses TIFF/EXIF tag 0x0112 from JPEG APP1, PNG eXIf, or WebP EXIF chunks.
// Returns 1 if no valid orientation tag is present.
func ExtractEXIFOrientation(format string, data []byte) int {
	var tiff []byte
	switch format {
	case "jpeg":
		tiff = findJPEGTIFF(data)
	case "png":
		tiff = findPNGTIFF(data)
	case "webp":
		tiff = findWebPTIFF(data)
	}
	if len(tiff) < 8 {
		return 1
	}
	return parseTIFFOrientation(tiff)
}

func findJPEGTIFF(data []byte) []byte {
	if len(data) < 4 || data[0] != 0xff || data[1] != 0xd8 {
		return nil
	}
	i := 2
	for i+4 <= len(data) {
		if data[i] != 0xff {
			break
		}
		for i < len(data) && data[i] == 0xff {
			i++
		}
		if i >= len(data) {
			break
		}
		marker := data[i]
		i++
		if marker == 0xd9 || marker == 0xda { // EOI or SOS
			break
		}
		if marker == 0x01 || (marker >= 0xd0 && marker <= 0xd7) {
			continue
		}
		if i+2 > len(data) {
			break
		}
		segLen := int(binary.BigEndian.Uint16(data[i : i+2]))
		if segLen < 2 || i+segLen > len(data) {
			break
		}
		payload := data[i+2 : i+segLen]
		if marker == 0xe1 && len(payload) > 6 && bytes.Equal(payload[:6], []byte("Exif\x00\x00")) {
			return payload[6:]
		}
		i += segLen
	}
	return nil
}

func findPNGTIFF(data []byte) []byte {
	if len(data) < 8 {
		return nil
	}
	i := 8
	for i+12 <= len(data) {
		chunkLen := int(binary.BigEndian.Uint32(data[i : i+4]))
		if chunkLen < 0 || i+12+chunkLen > len(data) {
			break
		}
		chunkType := string(data[i+4 : i+8])
		if chunkType == "eXIf" {
			payload := data[i+8 : i+8+chunkLen]
			if len(payload) > 6 && bytes.Equal(payload[:6], []byte("Exif\x00\x00")) {
				return payload[6:]
			}
			return payload
		}
		if chunkType == "IEND" {
			break
		}
		i += 12 + chunkLen
	}
	return nil
}

func findWebPTIFF(data []byte) []byte {
	if len(data) < 12 {
		return nil
	}
	i := 12
	for i+8 <= len(data) {
		chunkType := string(data[i : i+4])
		chunkLen := int(binary.LittleEndian.Uint32(data[i+4 : i+8]))
		if chunkLen < 0 || i+8+chunkLen > len(data) {
			break
		}
		if chunkType == "EXIF" {
			payload := data[i+8 : i+8+chunkLen]
			if len(payload) > 6 && bytes.Equal(payload[:6], []byte("Exif\x00\x00")) {
				return payload[6:]
			}
			return payload
		}
		step := 8 + chunkLen
		if chunkLen%2 == 1 {
			step++
		}
		i += step
	}
	return nil
}

func parseTIFFOrientation(tiff []byte) int {
	var bo binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 1
	}
	if bo.Uint16(tiff[2:4]) != 0x002a {
		return 1
	}
	ifdOffset := int(bo.Uint32(tiff[4:8]))
	if ifdOffset < 8 || ifdOffset+2 > len(tiff) {
		return 1
	}
	count := int(bo.Uint16(tiff[ifdOffset : ifdOffset+2]))
	pos := ifdOffset + 2
	for idx := 0; idx < count && pos+12 <= len(tiff); idx++ {
		tag := bo.Uint16(tiff[pos : pos+2])
		typ := bo.Uint16(tiff[pos+2 : pos+4])
		valCount := bo.Uint32(tiff[pos+4 : pos+8])
		if tag == 0x0112 && typ == 3 && valCount >= 1 {
			val := int(bo.Uint16(tiff[pos+8 : pos+10]))
			if val >= 1 && val <= 8 {
				return val
			}
			return 1
		}
		pos += 12
	}
	return 1
}

// IsTempOrIgnoredFilename filters out partial sync files and OS metadata files in Drive outputs.
func IsTempOrIgnoredFilename(name string) bool {
	if name == "" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "~") {
		return true
	}
	lower := strings.ToLower(name)
	switch lower {
	case "desktop.ini", "thumbs.db":
		return true
	}
	for _, suffix := range []string{".tmp", ".part", ".partial", ".crdownload", ".download", ".incomplete"} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

// IsValidMediaHeader verifies that an output artifact has a genuine image or video header
// rather than an HTML error page, JSON response, or truncated zero-byte file.
func IsValidMediaHeader(header []byte, filename string) bool {
	if len(header) < 4 {
		return false
	}
	if DetectImageFormat(header) != "" {
		return true
	}
	// GIF87a / GIF89a
	if len(header) >= 6 && (bytes.Equal(header[:6], []byte("GIF87a")) || bytes.Equal(header[:6], []byte("GIF89a"))) {
		return true
	}
	// MP4 / MOV ISO BMFF ftyp box
	if len(header) >= 12 && bytes.Equal(header[4:8], []byte("ftyp")) {
		return true
	}
	// WebM / Matroska EBML header
	if bytes.Equal(header[:4], []byte{0x1a, 0x45, 0xdf, 0xa3}) {
		return true
	}
	// AVI RIFF
	if len(header) >= 12 && bytes.Equal(header[:4], []byte("RIFF")) && bytes.Equal(header[8:12], []byte("AVI ")) {
		return true
	}
	// Guard against text/html or JSON masquerading as media
	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".mp4", ".mov", ".webm", ".mkv", ".avi":
		return false
	}
	return false
}

// WriteFileAtomic writes data to a temporary file in the target's parent directory, syncs it,
// and renames it atomically to dstPath.
func WriteFileAtomic(dstPath string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".starcomfyctl-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if perm != 0 {
		_ = os.Chmod(tmpName, perm)
	}
	if err := os.Rename(tmpName, dstPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}
