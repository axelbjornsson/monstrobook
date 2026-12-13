package media

import (
	"errors"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
)

// ErrImageTooLarge reports a source image whose pixel count exceeds the
// resize limit.
var ErrImageTooLarge = errors.New("image dimensions too large")

const (
	resizeWeightBits  = 16
	resizeWeightScale = 1 << resizeWeightBits
	resizeWeightHalf  = 1 << (resizeWeightBits - 1)
	resizeJPEGQuality = 85
	resizeMaxPixels   = 100_000_000
)

// resizeImageNative scales input to output using pure Go JPEG/PNG decoders and
// encoders with a separable bilinear/area-averaging filter. It matches ffmpeg
// `-vf scale=W:H` dimension semantics and returns false on unsupported formats,
// invalid dimensions, or I/O/codec errors so the caller can fall back to ffmpeg.
// A source over resizeMaxPixels is an error, not a fallback: ffmpeg would
// decode the same decompression bomb.
func resizeImageNative(input, output string, width, height int) (bool, error) {
	if width <= 0 && height <= 0 {
		return false, nil
	}

	f, err := os.Open(input)
	if err != nil {
		return false, nil
	}
	defer f.Close() //nolint:errcheck // read-only
	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		return false, nil
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > resizeMaxPixels {
		return false, ErrImageTooLarge
	}
	// Check scaled output dimensions before the ext check and before decoding:
	// an extreme-aspect source (e.g. 1x50000) requested at width=4096, height=-1
	// would otherwise hand an enormous resize to ffmpeg for webp outputs.
	dstW, dstH := scaledDimensions(cfg.Width, cfg.Height, width, height)
	if dstW > 0 && dstH > 0 && int64(dstW)*int64(dstH) > resizeMaxPixels {
		return false, ErrImageTooLarge
	}
	// Only jpg/png outputs are encoded natively; other outputs (webp) go to
	// ffmpeg, but the source and destination size checks above still apply.
	ext := strings.ToLower(filepath.Ext(output))
	if ext != ".jpg" && ext != ".jpeg" && ext != ".png" {
		return false, nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return false, nil
	}
	src, _, err := image.Decode(f)
	if err != nil {
		return false, nil
	}

	srcBounds := src.Bounds()
	srcW, srcH := srcBounds.Dx(), srcBounds.Dy()
	if srcW <= 0 || srcH <= 0 {
		return false, nil
	}

	dstW, dstH = scaledDimensions(srcW, srcH, width, height)
	if dstW <= 0 || dstH <= 0 {
		return false, nil
	}
	if int64(dstW)*int64(dstH) > resizeMaxPixels {
		return false, ErrImageTooLarge
	}

	var dst image.Image
	switch img := src.(type) {
	case *image.RGBA:
		pix := scalePix4(img.Pix, img.Stride, img.Rect, dstW, dstH)
		dst = &image.RGBA{Pix: pix, Stride: dstW * 4, Rect: image.Rect(0, 0, dstW, dstH)}
	case *image.NRGBA:
		if img.Opaque() {
			pix := scalePix4(img.Pix, img.Stride, img.Rect, dstW, dstH)
			dst = &image.NRGBA{Pix: pix, Stride: dstW * 4, Rect: image.Rect(0, 0, dstW, dstH)}
		} else {
			// Premultiply via RGBA so transparent edges do not bleed dark fringes.
			rgba := image.NewRGBA(image.Rect(0, 0, srcW, srcH))
			draw.Draw(rgba, rgba.Bounds(), src, srcBounds.Min, draw.Src)
			pix := scalePix4(rgba.Pix, rgba.Stride, rgba.Rect, dstW, dstH)
			dst = &image.RGBA{Pix: pix, Stride: dstW * 4, Rect: image.Rect(0, 0, dstW, dstH)}
		}
	default:
		rgba := image.NewRGBA(image.Rect(0, 0, srcW, srcH))
		draw.Draw(rgba, rgba.Bounds(), src, srcBounds.Min, draw.Src)
		pix := scalePix4(rgba.Pix, rgba.Stride, rgba.Rect, dstW, dstH)
		dst = &image.RGBA{Pix: pix, Stride: dstW * 4, Rect: image.Rect(0, 0, dstW, dstH)}
	}

	return writeEncodedAtomic(output, ext, dst), nil
}

func scaledDimensions(srcW, srcH, width, height int) (int, int) {
	switch {
	case width > 0 && height > 0:
		return width, height
	case width > 0:
		return width, max(1, int(math.Round(float64(srcH)*float64(width)/float64(srcW))))
	default:
		return max(1, int(math.Round(float64(srcW)*float64(height)/float64(srcH)))), height
	}
}

func writeEncodedAtomic(output, ext string, img image.Image) bool {
	tmp, err := os.CreateTemp(filepath.Dir(output), ".resize-*")
	if err != nil {
		return false
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}

	switch ext {
	case ".jpg", ".jpeg":
		err = jpeg.Encode(tmp, img, &jpeg.Options{Quality: resizeJPEGQuality})
	case ".png":
		err = png.Encode(tmp, img)
	}
	if err != nil {
		cleanup()
		return false
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return false
	}
	if err := os.Rename(tmpName, output); err != nil {
		_ = os.Remove(tmpName)
		return false
	}
	return true
}

type sampleWeight struct {
	idx    int
	weight uint32
}

type axisKernel struct {
	offsets []int
	weights []sampleWeight
}

// buildAxisKernel precomputes 1D resampling taps with fixed-point weights summing
// to resizeWeightScale per destination coordinate. Downscaling uses exact box
// area averaging; upscaling uses bilinear interpolation.
func buildAxisKernel(srcN, dstN int) axisKernel {
	offsets := make([]int, dstN+1)
	var weights []sampleWeight
	if dstN >= srcN {
		weights = make([]sampleWeight, 0, dstN*2)
	} else {
		weights = make([]sampleWeight, 0, srcN+dstN)
	}

	scale := float64(srcN) / float64(dstN)
	for d := range dstN {
		offsets[d] = len(weights)

		switch {
		case dstN == srcN:
			weights = append(weights, sampleWeight{idx: d, weight: resizeWeightScale})
		case srcN == 1:
			weights = append(weights, sampleWeight{idx: 0, weight: resizeWeightScale})
		case dstN < srcN:
			s0 := max(0.0, float64(d)*scale)
			s1 := min(float64(srcN), float64(d+1)*scale)
			start := max(0, int(math.Floor(s0)))
			end := min(srcN-1, int(math.Ceil(s1))-1)
			if end < start {
				end = start
			}
			total := s1 - s0
			if total <= 0 {
				weights = append(weights, sampleWeight{idx: start, weight: resizeWeightScale})
				continue
			}
			invTotal := 1.0 / total
			var cum float64
			var prevQuant uint32
			for s := start; s <= end; s++ {
				ov := min(float64(s+1), s1) - max(float64(s), s0)
				if ov < 0 {
					ov = 0
				}
				cum += ov * invTotal * float64(resizeWeightScale)
				curQuant := uint32(math.Round(cum))
				if s == end || curQuant > resizeWeightScale {
					curQuant = resizeWeightScale
				}
				if curQuant < prevQuant {
					curQuant = prevQuant
				}
				w := curQuant - prevQuant
				prevQuant = curQuant
				if w > 0 {
					weights = append(weights, sampleWeight{idx: s, weight: w})
				}
			}
		default:
			pos := (float64(d)+0.5)*scale - 0.5
			if pos <= 0 {
				weights = append(weights, sampleWeight{idx: 0, weight: resizeWeightScale})
			} else if pos >= float64(srcN-1) {
				weights = append(weights, sampleWeight{idx: srcN - 1, weight: resizeWeightScale})
			} else {
				s0 := int(math.Floor(pos))
				s1 := min(s0+1, srcN-1)
				frac := pos - float64(s0)
				w1 := uint32(math.Round(frac * resizeWeightScale))
				w0 := resizeWeightScale - w1
				if w0 > 0 {
					weights = append(weights, sampleWeight{idx: s0, weight: w0})
				}
				if w1 > 0 {
					weights = append(weights, sampleWeight{idx: s1, weight: w1})
				}
			}
		}
	}
	offsets[dstN] = len(weights)
	return axisKernel{offsets: offsets, weights: weights}
}

// scalePix4 resizes a 4-byte-per-pixel slice (RGBA or NRGBA) to dstW x dstH
// using a two-pass separable filter.
func scalePix4(srcPix []uint8, srcStride int, srcRect image.Rectangle, dstW, dstH int) []uint8 {
	srcW, srcH := srcRect.Dx(), srcRect.Dy()
	dstStride := dstW * 4

	if dstW == srcW && dstH == srcH {
		dstPix := make([]uint8, dstH*dstStride)
		for y := range srcH {
			srcOff := y * srcStride
			dstOff := y * dstStride
			copy(dstPix[dstOff:dstOff+dstStride], srcPix[srcOff:srcOff+dstStride])
		}
		return dstPix
	}

	// Horizontal pass: srcW x srcH -> dstW x srcH.
	var interm []uint8
	var intermStride int
	if dstW == srcW {
		interm = srcPix
		intermStride = srcStride
	} else {
		hk := buildAxisKernel(srcW, dstW)
		intermStride = dstStride
		interm = make([]uint8, srcH*intermStride)
		rowBytes := srcW * 4
		for y := range srcH {
			srcRow := srcPix[y*srcStride : y*srcStride+rowBytes]
			dstRow := interm[y*intermStride : y*intermStride+intermStride]
			for dx := range dstW {
				taps := hk.weights[hk.offsets[dx]:hk.offsets[dx+1]]
				var r, g, b, a uint32
				for _, t := range taps {
					off := t.idx * 4
					w := t.weight
					r += uint32(srcRow[off]) * w
					g += uint32(srcRow[off+1]) * w
					b += uint32(srcRow[off+2]) * w
					a += uint32(srcRow[off+3]) * w
				}
				dOff := dx * 4
				dstRow[dOff] = uint8((r + resizeWeightHalf) >> resizeWeightBits)
				dstRow[dOff+1] = uint8((g + resizeWeightHalf) >> resizeWeightBits)
				dstRow[dOff+2] = uint8((b + resizeWeightHalf) >> resizeWeightBits)
				dstRow[dOff+3] = uint8((a + resizeWeightHalf) >> resizeWeightBits)
			}
		}
	}

	if dstH == srcH {
		return interm
	}

	// Vertical pass: dstW x srcH -> dstW x dstH.
	vk := buildAxisKernel(srcH, dstH)
	dstPix := make([]uint8, dstH*dstStride)
	acc := make([]uint32, dstStride)
	for dy := range dstH {
		taps := vk.weights[vk.offsets[dy]:vk.offsets[dy+1]]
		dstRow := dstPix[dy*dstStride : dy*dstStride+dstStride]
		if len(taps) == 1 {
			srcOff := taps[0].idx * intermStride
			copy(dstRow, interm[srcOff:srcOff+dstStride])
			continue
		}
		clear(acc)
		for _, t := range taps {
			srcOff := t.idx * intermStride
			srcRow := interm[srcOff : srcOff+dstStride]
			w := t.weight
			for i := range acc {
				acc[i] += uint32(srcRow[i]) * w
			}
		}
		for i, v := range acc {
			dstRow[i] = uint8((v + resizeWeightHalf) >> resizeWeightBits)
		}
	}
	return dstPix
}
