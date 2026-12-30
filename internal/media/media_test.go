package media_test

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"starcomfyctl/internal/apperr"
	"starcomfyctl/internal/media"
)

func makePNGBytes(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func injectJPEGExifOrientation(jpegData []byte, orientation uint16) []byte {
	// Minimal little-endian TIFF header + 1 IFD entry for Orientation (0x0112).
	tiff := make([]byte, 8+2+12+4)
	copy(tiff[0:2], "II")
	binary.LittleEndian.PutUint16(tiff[2:4], 0x002a)
	binary.LittleEndian.PutUint32(tiff[4:8], 8)
	binary.LittleEndian.PutUint16(tiff[8:10], 1) // 1 IFD entry
	binary.LittleEndian.PutUint16(tiff[10:12], 0x0112)
	binary.LittleEndian.PutUint16(tiff[12:14], 3) // SHORT
	binary.LittleEndian.PutUint32(tiff[14:18], 1) // count 1
	binary.LittleEndian.PutUint16(tiff[18:20], orientation)

	payload := append([]byte("Exif\x00\x00"), tiff...)
	seg := make([]byte, 4+len(payload))
	seg[0] = 0xff
	seg[1] = 0xe1
	binary.BigEndian.PutUint16(seg[2:4], uint16(2+len(payload)))
	copy(seg[4:], payload)

	out := make([]byte, 0, len(jpegData)+len(seg))
	out = append(out, jpegData[:2]...)
	out = append(out, seg...)
	out = append(out, jpegData[2:]...)
	return out
}

func TestChineseSpacesPathBoundariesAndMaliciousNames(t *testing.T) {
	root := t.TempDir()
	ws := filepath.Join(root, "中文 工作区")
	assets := filepath.Join(ws, "素材 assets")
	outputs := filepath.Join(ws, "成品 outputs")
	outside := filepath.Join(root, "outside")
	for _, d := range []string{assets, outputs, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	rawPNG := makePNGBytes(t, 2, 3, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	inFile := filepath.Join(assets, "水墨 01.png")
	outsideFile := filepath.Join(outside, "secret.png")
	if err := os.WriteFile(inFile, rawPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outsideFile, rawPNG, 0o600); err != nil {
		t.Fatal(err)
	}

	// Valid Chinese + space relative path
	vi, err := media.LoadAndValidateImage(ws, []string{assets}, "素材 assets/水墨 01.png", media.HardMaxImageBytes, media.HardMaxImagePixels)
	if err != nil {
		t.Fatalf("expected Chinese/space path to pass, got %v", err)
	}
	if vi.Width != 2 || vi.Height != 3 || vi.Format != "png" {
		t.Fatalf("unexpected image metadata: %+v", vi)
	}

	// Traversal outside inputs must return PATH_DENIED (exit 2)
	_, err = media.LoadAndValidateImage(ws, []string{assets}, "../outside/secret.png", media.HardMaxImageBytes, media.HardMaxImagePixels)
	if ae := apperr.As(err); ae == nil || ae.Code != apperr.CodePathDenied || ae.ExitCode != 2 {
		t.Fatalf("expected PATH_DENIED, got %v", err)
	}

	// URL and remote: must return INVALID_ARGUMENT (exit 2)
	for _, bad := range []string{"https://example.com/a.png", "remote:input.png"} {
		_, err = media.LoadAndValidateImage(ws, []string{assets}, bad, media.HardMaxImageBytes, media.HardMaxImagePixels)
		if ae := apperr.As(err); ae == nil || ae.Code != apperr.CodeInvalidArgument {
			t.Fatalf("expected INVALID_ARGUMENT for %s, got %v", bad, err)
		}
	}

	// Output directory traversal must return PATH_DENIED
	if _, err := media.ResolveOutputDir(ws, outputs, "../outside", "61f5570f1ac24c37bcf18786f7030c84"); apperr.As(err) == nil || apperr.As(err).Code != apperr.CodePathDenied {
		t.Fatalf("expected output traversal PATH_DENIED, got %v", err)
	}

	// Malicious remote filenames
	for _, badName := range []string{"", ".", "..", "../a.png", `sub\a.png`, "sub/a.png", "C:a.png", "CON.png", "NUL", "bad. ", "a\x00b.png"} {
		if _, err := media.ValidateSafeFilename(badName); err == nil {
			t.Fatalf("expected malicious filename %q to be rejected", badName)
		}
	}
}

func TestPixelLimitAndEXIFOrientationTranspose(t *testing.T) {
	ws := t.TempDir()
	assets := filepath.Join(ws, "assets")
	_ = os.MkdirAll(assets, 0o755)

	// 4x3 = 12 pixels exceeds custom maxPixels=10
	png12 := makePNGBytes(t, 4, 3, color.RGBA{R: 200, G: 100, B: 50, A: 255})
	p12 := filepath.Join(assets, "big.png")
	_ = os.WriteFile(p12, png12, 0o600)
	if _, err := media.LoadAndValidateImage(ws, []string{assets}, "assets/big.png", 1024*1024, 10); apperr.As(err) == nil || apperr.As(err).Code != apperr.CodeInvalidImage {
		t.Fatalf("expected INVALID_IMAGE when exceeding maxPixels, got %v", err)
	}

	// Non-image bytes masquerading as .png
	fakePath := filepath.Join(assets, "fake.png")
	_ = os.WriteFile(fakePath, []byte("<html>not an image</html>"), 0o600)
	if _, err := media.LoadAndValidateImage(ws, []string{assets}, "assets/fake.png", 1024*1024, 1000); apperr.As(err) == nil || apperr.As(err).Code != apperr.CodeInvalidImage {
		t.Fatalf("expected INVALID_IMAGE for fake png, got %v", err)
	}

	// JPEG 4x2 with EXIF Orientation 6 (Rotate 90 CW -> expected 2x4 RGB PNG!)
	srcImg := image.NewRGBA(image.Rect(0, 0, 4, 2))
	for y := 0; y < 2; y++ {
		for x := 0; x < 4; x++ {
			srcImg.SetRGBA(x, y, color.RGBA{R: 220, G: 40, B: 40, A: 255})
		}
	}
	var jpgBuf bytes.Buffer
	if err := jpeg.Encode(&jpgBuf, srcImg, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	exifJPG := injectJPEGExifOrientation(jpgBuf.Bytes(), 6)
	jpgPath := filepath.Join(assets, "rot.jpg")
	_ = os.WriteFile(jpgPath, exifJPG, 0o600)

	vi, err := media.LoadAndValidateImage(ws, []string{assets}, "assets/rot.jpg", 1024*1024, 1000)
	if err != nil {
		t.Fatalf("LoadAndValidateImage exif jpg: %v", err)
	}
	if vi.Orientation != 6 {
		t.Fatalf("expected EXIF orientation 6, got %d", vi.Orientation)
	}
	outPNG, err := media.EncodeNormalizedRGBPNG(vi)
	if err != nil {
		t.Fatalf("EncodeNormalizedRGBPNG: %v", err)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(outPNG))
	if err != nil {
		t.Fatalf("DecodeConfig output PNG: %v", err)
	}
	if cfg.Width != 2 || cfg.Height != 4 {
		t.Fatalf("expected rotated dimensions 2x4, got %dx%d", cfg.Width, cfg.Height)
	}
}
