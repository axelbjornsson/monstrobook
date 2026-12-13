package media

import (
	"bytes"
	"context"
	be "encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTestPNG(t *testing.T, path string, img image.Image) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatalf("encode png %s: %v", path, err)
	}
}

func writeTestJPEG(t *testing.T, path string, img image.Image) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	defer f.Close()
	if err := jpeg.Encode(f, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatalf("encode jpeg %s: %v", path, err)
	}
}

func makeGradientNRGBA(w, h int, alpha uint8) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8((x * 255) / max(1, w-1)),
				G: uint8((y * 255) / max(1, h-1)),
				B: 128,
				A: alpha,
			})
		}
	}
	return img
}

func decodeFile(t *testing.T, path string) (image.Image, string) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	img, format, err := image.Decode(f)
	if err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return img, format
}

func TestResizeImageNative_RoundTripsAndDimensions(t *testing.T) {
	dir := t.TempDir()
	srcPNG := filepath.Join(dir, "src.png")
	srcJPG := filepath.Join(dir, "src.jpg")
	writeTestPNG(t, srcPNG, makeGradientNRGBA(400, 200, 255))
	writeTestJPEG(t, srcJPG, makeGradientNRGBA(300, 200, 255))

	tests := []struct {
		name       string
		input      string
		output     string
		width      int
		height     int
		wantFormat string
		wantW      int
		wantH      int
	}{
		{
			name:       "png downscale exact",
			input:      srcPNG,
			output:     filepath.Join(dir, "out_exact.png"),
			width:      120,
			height:     80,
			wantFormat: "png",
			wantW:      120,
			wantH:      80,
		},
		{
			name:       "png downscale width with -1 height",
			input:      srcPNG,
			output:     filepath.Join(dir, "out_w_aspect.png"),
			width:      100,
			height:     -1,
			wantFormat: "png",
			wantW:      100,
			wantH:      50,
		},
		{
			name:       "png upscale height with -1 width",
			input:      srcPNG,
			output:     filepath.Join(dir, "out_h_aspect.png"),
			width:      -1,
			height:     400,
			wantFormat: "png",
			wantW:      800,
			wantH:      400,
		},
		{
			name:       "jpeg downscale exact",
			input:      srcJPG,
			output:     filepath.Join(dir, "out_exact.jpg"),
			width:      150,
			height:     100,
			wantFormat: "jpeg",
			wantW:      150,
			wantH:      100,
		},
		{
			name:       "jpeg aspect rounding",
			input:      srcJPG,
			output:     filepath.Join(dir, "out_round.jpeg"),
			width:      100,
			height:     -1,
			wantFormat: "jpeg",
			wantW:      100,
			wantH:      67,
		},
		{
			name:       "jpeg same size",
			input:      srcJPG,
			output:     filepath.Join(dir, "out_same.JPG"),
			width:      300,
			height:     200,
			wantFormat: "jpeg",
			wantW:      300,
			wantH:      200,
		},
		{
			name:       "cross format png to jpeg",
			input:      srcPNG,
			output:     filepath.Join(dir, "cross.JPEG"),
			width:      200,
			height:     0,
			wantFormat: "jpeg",
			wantW:      200,
			wantH:      100,
		},
		{
			name:       "cross format jpeg to png",
			input:      srcJPG,
			output:     filepath.Join(dir, "cross.PNG"),
			width:      0,
			height:     100,
			wantFormat: "png",
			wantW:      150,
			wantH:      100,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if ok, err := resizeImageNative(tc.input, tc.output, tc.width, tc.height); err != nil || !ok {
				t.Fatalf("resizeImageNative(%q, %q, %d, %d) = false, want true", tc.input, tc.output, tc.width, tc.height)
			}
			img, format := decodeFile(t, tc.output)
			if format != tc.wantFormat {
				t.Errorf("decoded format = %q, want %q", format, tc.wantFormat)
			}
			if got := img.Bounds().Size(); got != image.Pt(tc.wantW, tc.wantH) {
				t.Errorf("decoded size = %v, want %dx%d", got, tc.wantW, tc.wantH)
			}
		})
	}

	// Ensure no leftover temp files remain in dir.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".resize-") {
			t.Errorf("leftover temp file found: %s", e.Name())
		}
	}
}

func TestResizeImageNative_TransparentPNG(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "alpha.png")
	dst := filepath.Join(dir, "alpha_small.png")

	// Left half opaque red, right half fully transparent.
	img := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	for y := range 4 {
		for x := range 2 {
			img.SetNRGBA(x, y, color.NRGBA{R: 255, G: 0, B: 0, A: 255})
		}
		for x := 2; x < 4; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 0, G: 0, B: 0, A: 0})
		}
	}
	writeTestPNG(t, src, img)

	if ok, err := resizeImageNative(src, dst, 2, 2); err != nil || !ok {
		t.Fatal("resizeImageNative returned false for transparent PNG")
	}
	out, _ := decodeFile(t, dst)
	if got := out.Bounds().Size(); got != image.Pt(2, 2) {
		t.Fatalf("size = %v, want 2x2", got)
	}
	r, _, _, a := out.At(0, 0).RGBA()
	if r>>8 < 250 || a>>8 < 250 {
		t.Errorf("left pixel RGBA = (%d, _, _, %d), want opaque red", r>>8, a>>8)
	}
	_, _, _, aRight := out.At(1, 0).RGBA()
	if aRight != 0 {
		t.Errorf("right pixel alpha = %d, want 0", aRight)
	}
}

func TestResizeImageNative_FallbacksReturnFalse(t *testing.T) {
	dir := t.TempDir()
	srcPNG := filepath.Join(dir, "src.png")
	writeTestPNG(t, srcPNG, makeGradientNRGBA(64, 64, 255))

	corruptFile := filepath.Join(dir, "corrupt.jpg")
	if err := os.WriteFile(corruptFile, []byte("not an image"), 0o644); err != nil {
		t.Fatal(err)
	}

	webpInput := filepath.Join(dir, "in.webp")
	if err := os.WriteFile(webpInput, []byte("RIFF\x00\x00\x00\x00WEBPVP8 "), 0o644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name   string
		input  string
		output string
		width  int
		height int
	}{
		{"webp output", srcPNG, filepath.Join(dir, "out.webp"), 32, 32},
		{"uppercase webp output", srcPNG, filepath.Join(dir, "out.WEBP"), 32, 32},
		{"gif output", srcPNG, filepath.Join(dir, "out.gif"), 32, 32},
		{"no extension output", srcPNG, filepath.Join(dir, "out"), 32, 32},
		{"both dimensions -1", srcPNG, filepath.Join(dir, "dim1.png"), -1, -1},
		{"both dimensions 0", srcPNG, filepath.Join(dir, "dim2.png"), 0, 0},
		{"negative and zero dimensions", srcPNG, filepath.Join(dir, "dim3.png"), -1, 0},
		{"missing input", filepath.Join(dir, "missing.png"), filepath.Join(dir, "miss.png"), 32, 32},
		{"corrupt input", corruptFile, filepath.Join(dir, "corrupt_out.jpg"), 32, 32},
		{"webp input", webpInput, filepath.Join(dir, "from_webp.jpg"), 32, 32},
		{"missing output dir", srcPNG, filepath.Join(dir, "no_such_dir", "out.png"), 32, 32},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if ok, err := resizeImageNative(tc.input, tc.output, tc.width, tc.height); ok || err != nil {
				t.Fatalf("resizeImageNative(%q, %q, %d, %d) = true, want false", tc.input, tc.output, tc.width, tc.height)
			}
			if _, err := os.Stat(tc.output); err == nil {
				t.Errorf("output file %q should not exist on false return", tc.output)
			}
		})
	}
}

func TestBuildAxisKernel_WeightSum(t *testing.T) {
	cases := [][2]int{
		{1, 1},
		{1, 5},
		{5, 1},
		{4, 2},
		{2, 4},
		{7, 3},
		{3, 7},
		{100, 30},
		{30, 100},
		{10000, 1},
	}
	for _, c := range cases {
		k := buildAxisKernel(c[0], c[1])
		if len(k.offsets) != c[1]+1 {
			t.Fatalf("(%d->%d) offsets len = %d, want %d", c[0], c[1], len(k.offsets), c[1]+1)
		}
		for d := range c[1] {
			var sum uint32
			for _, tap := range k.weights[k.offsets[d]:k.offsets[d+1]] {
				if tap.idx < 0 || tap.idx >= c[0] {
					t.Fatalf("(%d->%d) dst %d tap idx %d out of range", c[0], c[1], d, tap.idx)
				}
				sum += tap.weight
			}
			if sum != resizeWeightScale {
				t.Fatalf("(%d->%d) dst %d weight sum = %d, want %d", c[0], c[1], d, sum, resizeWeightScale)
			}
		}
	}
}

func TestScalePix4_SubImageAndAreaAverage(t *testing.T) {
	// 4x4 canvas with 2x2 sub-image at (1, 1) -> (3, 3).
	canvas := image.NewRGBA(image.Rect(0, 0, 4, 4))
	canvas.SetRGBA(1, 1, color.RGBA{R: 0, G: 0, B: 0, A: 255})
	canvas.SetRGBA(2, 1, color.RGBA{R: 100, G: 0, B: 0, A: 255})
	canvas.SetRGBA(1, 2, color.RGBA{R: 0, G: 200, B: 0, A: 255})
	canvas.SetRGBA(2, 2, color.RGBA{R: 100, G: 200, B: 0, A: 255})

	sub := canvas.SubImage(image.Rect(1, 1, 3, 3)).(*image.RGBA)
	pix := scalePix4(sub.Pix, sub.Stride, sub.Rect, 1, 1)
	if len(pix) != 4 {
		t.Fatalf("len(pix) = %d, want 4", len(pix))
	}
	want := [4]uint8{50, 100, 0, 255}
	for i := range 4 {
		if pix[i] != want[i] {
			t.Errorf("channel %d = %d, want %d", i, pix[i], want[i])
		}
	}

	// Solid color invariance on 13x17 -> 3x5 downscale and 3x5 -> 19x23 upscale.
	solid := image.NewRGBA(image.Rect(0, 0, 13, 17))
	c := color.RGBA{R: 123, G: 45, B: 67, A: 255}
	for y := range 17 {
		for x := range 13 {
			solid.SetRGBA(x, y, c)
		}
	}
	down := scalePix4(solid.Pix, solid.Stride, solid.Rect, 3, 5)
	for i := 0; i < len(down); i += 4 {
		if down[i] != c.R || down[i+1] != c.G || down[i+2] != c.B || down[i+3] != c.A {
			t.Fatalf("solid downscale pixel %d = %v, want %v", i/4, down[i:i+4], c)
		}
	}
	up := scalePix4(down, 3*4, image.Rect(0, 0, 3, 5), 19, 23)
	for i := 0; i < len(up); i += 4 {
		if up[i] != c.R || up[i+1] != c.G || up[i+2] != c.B || up[i+3] != c.A {
			t.Fatalf("solid upscale pixel %d = %v, want %v", i/4, up[i:i+4], c)
		}
	}
}

func TestResizeImageNative_RejectsOversizedSource(t *testing.T) {
	dir := t.TempDir()
	// Header-only PNG declaring 20000x20000 (400 MP) with no pixel data.
	var b bytes.Buffer
	b.WriteString("\x89PNG\r\n\x1a\n")
	ihdr := make([]byte, 13)
	be.BigEndian.PutUint32(ihdr[0:], 20000)
	be.BigEndian.PutUint32(ihdr[4:], 20000)
	ihdr[8], ihdr[9] = 8, 6
	_ = be.Write(&b, be.BigEndian, uint32(len(ihdr)))
	chunk := append([]byte("IHDR"), ihdr...)
	b.Write(chunk)
	_ = be.Write(&b, be.BigEndian, crc32.ChecksumIEEE(chunk))
	src := filepath.Join(dir, "bomb.png")
	if err := os.WriteFile(src, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out.png")
	ok, err := resizeImageNative(src, out, 32, 32)
	if ok || !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("resizeImageNative = %v, %v; want false, ErrImageTooLarge", ok, err)
	}
	if err := ResizeImage(context.Background(), src, filepath.Join(dir, "out.webp"), 32, 32); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("ResizeImage err = %v, want ErrImageTooLarge", err)
	}
	// Extreme-aspect small source (1x50000 = 50k px) scaled to width=4096, height=-1
	// would produce a 4096x204800000 destination and must also be rejected for webp.
	var tall bytes.Buffer
	tall.WriteString("\x89PNG\r\n\x1a\n")
	tallIHDR := make([]byte, 13)
	be.BigEndian.PutUint32(tallIHDR[0:], 1)
	be.BigEndian.PutUint32(tallIHDR[4:], 50000)
	tallIHDR[8], tallIHDR[9] = 8, 6
	_ = be.Write(&tall, be.BigEndian, uint32(len(tallIHDR)))
	tallChunk := append([]byte("IHDR"), tallIHDR...)
	tall.Write(tallChunk)
	_ = be.Write(&tall, be.BigEndian, crc32.ChecksumIEEE(tallChunk))
	tallSrc := filepath.Join(dir, "tall.png")
	if err := os.WriteFile(tallSrc, tall.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ResizeImage(context.Background(), tallSrc, filepath.Join(dir, "tall.webp"), 4096, -1); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("ResizeImage oversized dst webp err = %v, want ErrImageTooLarge", err)
	}
}

func TestTailBufferKeepsLastBytes(t *testing.T) {
	tb := &tailBuffer{max: 8}
	for _, s := range []string{"abc", "defg", "hijklmnopq", "rs"} {
		_, _ = tb.Write([]byte(s))
	}
	if got := tb.String(); got != "lmnopqrs" {
		t.Fatalf("tail = %q", got)
	}
}
