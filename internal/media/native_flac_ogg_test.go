package media

import (
	"bytes"
	"context"
	"encoding/base64"
	bin "encoding/binary"
	"math"
	"os"
	"path/filepath"
	"testing"

	"monstrobook/internal/testassert"
)

func TestProbeAndExtractCoverFLAC(t *testing.T) {
	if !FFmpegAvailable() {
		t.Skip("ffmpeg not available")
	}

	ctx := context.Background()
	dir := t.TempDir()

	jpgPath := filepath.Join(dir, "cover.jpg")
	if err := Run(ctx, "-y", "-f", "lavfi", "-i", "color=c=red:s=32x32", "-frames:v", "1", jpgPath); err != nil {
		t.Fatalf("create jpg cover: %v", err)
	}
	jpgBytes, err := os.ReadFile(jpgPath)
	testassert.NoError(t, err)

	pngPath := filepath.Join(dir, "cover.png")
	if err := Run(ctx, "-y", "-f", "lavfi", "-i", "color=c=blue:s=32x32", "-frames:v", "1", pngPath); err != nil {
		t.Fatalf("create png cover: %v", err)
	}
	pngBytes, err := os.ReadFile(pngPath)
	testassert.NoError(t, err)

	t.Run("mono_jpeg_tags_chapters", func(t *testing.T) {
		flacPath := filepath.Join(dir, "mono.flac")
		err := Run(ctx,
			"-y", "-f", "lavfi", "-i", "sine=frequency=440:duration=2.5:sample_rate=44100",
			"-i", jpgPath,
			"-map", "0:a", "-map", "1:v",
			"-c:a", "flac", "-c:v", "copy", "-disposition:v", "attached_pic",
			"-metadata", "title=FLAC Title",
			"-metadata", "artist=FLAC Artist",
			"-metadata", "album=FLAC Album",
			"-metadata", "album_artist=FLAC Album Artist",
			"-metadata", "genre=Audiobook",
			"-metadata", "date=2025",
			"-metadata", "track=3/10",
			"-metadata", "disc=1/2",
			"-metadata", "language=eng",
			"-metadata", "series=Test Series",
			"-metadata", "series-part=4",
			"-metadata", "CHAPTER001=00:00:00.000",
			"-metadata", "CHAPTER001NAME=Intro",
			"-metadata", "CHAPTER002=00:00:01.250",
			"-metadata", "CHAPTER002NAME=Main",
			flacPath,
		)
		if err != nil {
			t.Fatalf("create flac: %v", err)
		}

		want, err := ProbeAudio(ctx, flacPath)
		if err != nil {
			t.Fatalf("ProbeAudio: %v", err)
		}
		got, ok := openAndProbeFLAC(t, flacPath)
		if !ok {
			t.Fatal("probeFLAC returned ok=false")
		}

		assertProbesMatch(t, got, want, 0.001, 0.01)

		cover, codec, ok := openAndExtractCoverFLAC(t, flacPath)
		if !ok {
			t.Fatal("extractCoverFLAC returned ok=false")
		}
		if codec != "mjpeg" {
			t.Fatalf("cover codec = %q, want mjpeg", codec)
		}
		if !bytes.Equal(cover, jpgBytes) {
			t.Fatalf("extracted cover bytes (%d) differ from original (%d)", len(cover), len(jpgBytes))
		}
	})

	t.Run("stereo_png_no_chapters", func(t *testing.T) {
		flacPath := filepath.Join(dir, "stereo.flac")
		err := Run(ctx,
			"-y", "-f", "lavfi", "-i", "sine=frequency=440:duration=1.5:sample_rate=48000",
			"-ac", "2",
			"-i", pngPath,
			"-map", "0:a", "-map", "1:v",
			"-c:a", "flac", "-c:v", "copy", "-disposition:v", "attached_pic",
			"-metadata", "title=Stereo FLAC",
			flacPath,
		)
		if err != nil {
			t.Fatalf("create stereo flac: %v", err)
		}

		want, err := ProbeAudio(ctx, flacPath)
		if err != nil {
			t.Fatalf("ProbeAudio: %v", err)
		}
		got, ok := openAndProbeFLAC(t, flacPath)
		if !ok {
			t.Fatal("probeFLAC returned ok=false")
		}

		assertProbesMatch(t, got, want, 0.001, 0.01)

		cover, codec, ok := openAndExtractCoverFLAC(t, flacPath)
		if !ok {
			t.Fatal("extractCoverFLAC returned ok=false")
		}
		if codec != "png" {
			t.Fatalf("cover codec = %q, want png", codec)
		}
		if !bytes.Equal(cover, pngBytes) {
			t.Fatalf("extracted png bytes (%d) differ from original (%d)", len(cover), len(pngBytes))
		}
	})

	t.Run("no_cover", func(t *testing.T) {
		flacPath := filepath.Join(dir, "nocover.flac")
		if err := Run(ctx, "-y", "-f", "lavfi", "-i", "sine=frequency=440:duration=1.0:sample_rate=44100", "-c:a", "flac", flacPath); err != nil {
			t.Fatalf("create nocover flac: %v", err)
		}
		if _, _, ok := openAndExtractCoverFLAC(t, flacPath); ok {
			t.Fatal("extractCoverFLAC = ok, want false when no cover exists")
		}
	})
}

func TestProbeAndExtractCoverOggOpus(t *testing.T) {
	if !FFmpegAvailable() {
		t.Skip("ffmpeg not available")
	}

	ctx := context.Background()
	dir := t.TempDir()

	// Create a larger PNG (~100+ KB) so METADATA_BLOCK_PICTURE spans multiple Ogg pages.
	bigPNGPath := filepath.Join(dir, "big.png")
	if err := Run(ctx, "-y", "-f", "lavfi", "-i", "testsrc2=size=320x240:duration=1", "-frames:v", "1", bigPNGPath); err != nil {
		t.Fatalf("create big png: %v", err)
	}
	bigPNGBytes, err := os.ReadFile(bigPNGPath)
	testassert.NoError(t, err)
	b64Pic := encodeFLACPictureBase64("image/png", bigPNGBytes)

	opusPath := filepath.Join(dir, "multipage.opus")
	// Use 12s duration so file size > 64 KiB, exercising the tail seek window.
	err = Run(ctx,
		"-y", "-f", "lavfi", "-i", "sine=frequency=440:duration=12.0:sample_rate=48000",
		"-ac", "2", "-c:a", "libopus", "-b:a", "64k",
		"-metadata:s:a:0", "title=Opus Title",
		"-metadata:s:a:0", "artist=Opus Artist",
		"-metadata:s:a:0", "album=Opus Album",
		"-metadata:s:a:0", "track=2/5",
		"-metadata:s:a:0", "disc=1",
		"-metadata:s:a:0", "language=deu",
		"-metadata:s:a:0", "CHAPTER001=00:00:00.000",
		"-metadata:s:a:0", "CHAPTER001NAME=Part 1",
		"-metadata:s:a:0", "CHAPTER002=00:00:05.500",
		"-metadata:s:a:0", "CHAPTER002NAME=Part 2",
		"-metadata:s:a:0", "METADATA_BLOCK_PICTURE="+b64Pic,
		opusPath,
	)
	if err != nil {
		t.Fatalf("create opus: %v", err)
	}

	info, err := os.Stat(opusPath)
	testassert.NoError(t, err)
	if info.Size() <= oggTailScanBytes {
		t.Fatalf("opus test file size = %d, want > %d to exercise tail seek", info.Size(), oggTailScanBytes)
	}

	want, err := ProbeAudio(ctx, opusPath)
	if err != nil {
		t.Fatalf("ProbeAudio: %v", err)
	}
	got, ok := openAndProbeOgg(t, opusPath)
	if !ok {
		t.Fatal("probeOgg returned ok=false")
	}

	// ffprobe counts preSkip in Opus duration (~6.5ms difference); allow 20ms and 1% bitrate tolerance.
	assertProbesMatch(t, got, want, 0.02, 0.01)

	cover, codec, ok := openAndExtractCoverOgg(t, opusPath)
	if !ok {
		t.Fatal("extractCoverOgg returned ok=false")
	}
	if codec != "png" {
		t.Fatalf("cover codec = %q, want png", codec)
	}
	if !bytes.Equal(cover, bigPNGBytes) {
		t.Fatalf("extracted cover bytes (%d) differ from original (%d)", len(cover), len(bigPNGBytes))
	}
}

func TestProbeAndExtractCoverOggVorbis(t *testing.T) {
	if !FFmpegAvailable() {
		t.Skip("ffmpeg not available")
	}

	ctx := context.Background()
	dir := t.TempDir()

	jpgPath := filepath.Join(dir, "cover.jpg")
	if err := Run(ctx, "-y", "-f", "lavfi", "-i", "color=c=green:s=48x48", "-frames:v", "1", jpgPath); err != nil {
		t.Fatalf("create jpg: %v", err)
	}
	jpgBytes, err := os.ReadFile(jpgPath)
	testassert.NoError(t, err)
	b64Pic := encodeFLACPictureBase64("image/jpeg", jpgBytes)

	oggPath := filepath.Join(dir, "test.ogg")
	err = Run(ctx,
		"-y", "-f", "lavfi", "-i", "sine=frequency=440:duration=2.5:sample_rate=44100",
		"-ac", "2", "-c:a", "vorbis", "-strict", "-2",
		"-metadata:s:a:0", "title=Vorbis Title",
		"-metadata:s:a:0", "artist=Vorbis Artist",
		"-metadata:s:a:0", "track=5",
		"-metadata:s:a:0", "disc=3",
		"-metadata:s:a:0", "language=fra",
		"-metadata:s:a:0", "CHAPTER001=00:00:00.000",
		"-metadata:s:a:0", "CHAPTER001NAME=Ch 1",
		"-metadata:s:a:0", "CHAPTER002=00:00:01.500",
		"-metadata:s:a:0", "CHAPTER002NAME=Ch 2",
		"-metadata:s:a:0", "METADATA_BLOCK_PICTURE="+b64Pic,
		oggPath,
	)
	if err != nil {
		t.Fatalf("create vorbis ogg: %v", err)
	}

	want, err := ProbeAudio(ctx, oggPath)
	if err != nil {
		t.Fatalf("ProbeAudio: %v", err)
	}
	got, ok := openAndProbeOgg(t, oggPath)
	if !ok {
		t.Fatal("probeOgg returned ok=false")
	}

	assertProbesMatch(t, got, want, 0.001, 0.01)

	cover, codec, ok := openAndExtractCoverOgg(t, oggPath)
	if !ok {
		t.Fatal("extractCoverOgg returned ok=false")
	}
	if codec != "mjpeg" {
		t.Fatalf("cover codec = %q, want mjpeg", codec)
	}
	if !bytes.Equal(cover, jpgBytes) {
		t.Fatalf("extracted cover bytes (%d) differ from original (%d)", len(cover), len(jpgBytes))
	}

	t.Run("no_cover", func(t *testing.T) {
		noCoverPath := filepath.Join(dir, "nocover.ogg")
		if err := Run(ctx, "-y", "-f", "lavfi", "-i", "sine=frequency=440:duration=1.0:sample_rate=44100", "-ac", "2", "-c:a", "vorbis", "-strict", "-2", noCoverPath); err != nil {
			t.Fatalf("create nocover ogg: %v", err)
		}
		if _, _, ok := openAndExtractCoverOgg(t, noCoverPath); ok {
			t.Fatal("extractCoverOgg = ok, want false when no cover exists")
		}
	})
}

func TestNativeFlacOggInvalidInputs(t *testing.T) {
	if got, ok := probeFLAC(nil, 100); ok || got != nil {
		t.Fatalf("probeFLAC(nil) = (%v, %v), want (nil, false)", got, ok)
	}
	if data, codec, ok := extractCoverFLAC(nil, 100); ok || data != nil || codec != "" {
		t.Fatalf("extractCoverFLAC(nil) = (%v, %q, %v), want false", data, codec, ok)
	}
	if got, ok := probeOgg(nil, 100); ok || got != nil {
		t.Fatalf("probeOgg(nil) = (%v, %v), want (nil, false)", got, ok)
	}
	if data, codec, ok := extractCoverOgg(nil, 100); ok || data != nil || codec != "" {
		t.Fatalf("extractCoverOgg(nil) = (%v, %q, %v), want false", data, codec, ok)
	}

	dir := t.TempDir()
	writeTemp := func(name string, content []byte) (*os.File, int64) {
		t.Helper()
		p := filepath.Join(dir, name)
		testassert.NoError(t, os.WriteFile(p, content, 0600))
		f, err := os.Open(p)
		testassert.NoError(t, err)
		t.Cleanup(func() { _ = f.Close() })
		return f, int64(len(content))
	}

	cases := []struct {
		name    string
		content []byte
	}{
		{"empty", nil},
		{"text", []byte("not an audio file at all")},
		{"truncated_flac", []byte("fLaC\x80\x00\x00\x22")},
		{"flac_zero_samples", func() []byte {
			b := make([]byte, 42)
			copy(b, "fLaC")
			b[4] = 0x80 // isLast=1, type=0 (STREAMINFO)
			b[7] = 34
			// sampleRate=44100 (0x0AC44), channels=1 -> bytes 10..12 = 0x0A, 0xC4, 0x40; totalSamples=0
			b[8+10] = 0x0A
			b[8+11] = 0xC4
			b[8+12] = 0x40
			return b
		}()},
		{"flac_invalid_block_type_127", func() []byte {
			b := make([]byte, 64)
			copy(b, "fLaC")
			b[4] = 0xFF // isLast=1, type=127
			b[7] = 10
			return b
		}()},
		{"ogg_non_audio_bos", func() []byte {
			return buildSingleOggPage(0x02, 0, 1, 0, []byte("fishead\x00\x03\x00\x00\x00"))
		}()},
		{"ogg_opus_zero_duration", func() []byte {
			head := make([]byte, 19)
			copy(head, "OpusHead")
			head[8] = 1                                // version
			head[9] = 2                                // channels
			bin.LittleEndian.PutUint16(head[10:], 500) // preSkip = 500
			p0 := buildSingleOggPage(0x02, 0, 42, 0, head)
			tags := append([]byte("OpusTags"), make([]byte, 8)...)
			p1 := buildSingleOggPage(0x00, 400, 42, 1, tags) // granule 400 <= preSkip 500
			return append(p0, p1...)
		}()},
		{"ogg_opus_missing_opustags", func() []byte {
			head := make([]byte, 19)
			copy(head, "OpusHead")
			head[8] = 1
			head[9] = 2
			p0 := buildSingleOggPage(0x02, 0, 99, 0, head)
			p1 := buildSingleOggPage(0x04, 48000, 99, 1, []byte("NotOpusTags"))
			return append(p0, p1...)
		}()},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, sz := writeTemp(tc.name, tc.content)
			if got, ok := probeFLAC(f, sz); ok || got != nil {
				t.Errorf("probeFLAC = (%v, %v), want (nil, false)", got, ok)
			}
			if data, codec, ok := extractCoverFLAC(f, sz); ok || data != nil || codec != "" {
				t.Errorf("extractCoverFLAC = (%v, %q, %v), want false", data, codec, ok)
			}
			if got, ok := probeOgg(f, sz); ok || got != nil {
				t.Errorf("probeOgg = (%v, %v), want (nil, false)", got, ok)
			}
			if data, codec, ok := extractCoverOgg(f, sz); ok || data != nil || codec != "" {
				t.Errorf("extractCoverOgg = (%v, %q, %v), want false", data, codec, ok)
			}
		})
	}
}

func openAndProbeFLAC(t *testing.T, path string) (*AudioProbe, bool) {
	t.Helper()
	f, err := os.Open(path)
	testassert.NoError(t, err)
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	testassert.NoError(t, err)
	return probeFLAC(f, info.Size())
}

func openAndExtractCoverFLAC(t *testing.T, path string) ([]byte, string, bool) {
	t.Helper()
	f, err := os.Open(path)
	testassert.NoError(t, err)
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	testassert.NoError(t, err)
	return extractCoverFLAC(f, info.Size())
}

func openAndProbeOgg(t *testing.T, path string) (*AudioProbe, bool) {
	t.Helper()
	f, err := os.Open(path)
	testassert.NoError(t, err)
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	testassert.NoError(t, err)
	return probeOgg(f, info.Size())
}

func openAndExtractCoverOgg(t *testing.T, path string) ([]byte, string, bool) {
	t.Helper()
	f, err := os.Open(path)
	testassert.NoError(t, err)
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	testassert.NoError(t, err)
	return extractCoverOgg(f, info.Size())
}

func assertProbesMatch(t *testing.T, got, want *AudioProbe, durTol, bitRateRelTol float64) {
	t.Helper()
	if got.Format != want.Format {
		t.Errorf("Format = %q, want %q", got.Format, want.Format)
	}
	if math.Abs(got.Duration-want.Duration) > durTol {
		t.Errorf("Duration = %v, want %v (tol %v)", got.Duration, want.Duration, durTol)
	}
	assertPtrEqual(t, "Codec", got.Codec, want.Codec)
	assertPtrEqual(t, "TimeBase", got.TimeBase, want.TimeBase)
	assertPtrEqual(t, "Channels", got.Channels, want.Channels)
	assertPtrEqual(t, "ChannelLayout", got.ChannelLayout, want.ChannelLayout)
	assertPtrEqual(t, "Language", got.Language, want.Language)
	assertPtrEqual(t, "EmbeddedCoverArt", got.EmbeddedCoverArt, want.EmbeddedCoverArt)
	assertPtrEqual(t, "TrackNumFromMeta", got.TrackNumFromMeta, want.TrackNumFromMeta)
	assertPtrEqual(t, "DiscNumFromMeta", got.DiscNumFromMeta, want.DiscNumFromMeta)

	if (got.BitRate == nil) != (want.BitRate == nil) {
		t.Errorf("BitRate presence = %v, want %v", got.BitRate, want.BitRate)
	} else if got.BitRate != nil && want.BitRate != nil {
		rel := math.Abs(float64(*got.BitRate-*want.BitRate)) / float64(*want.BitRate)
		if rel > bitRateRelTol {
			t.Errorf("BitRate = %d, want %d (rel diff %v > %v)", *got.BitRate, *want.BitRate, rel, bitRateRelTol)
		}
	}

	if got.MetaTags != want.MetaTags {
		t.Errorf("MetaTags =\n  %+v\nwant:\n  %+v", got.MetaTags, want.MetaTags)
	}

	if len(got.Chapters) != len(want.Chapters) {
		t.Fatalf("len(Chapters) = %d, want %d", len(got.Chapters), len(want.Chapters))
	}
	for i := range got.Chapters {
		g, w := got.Chapters[i], want.Chapters[i]
		if g.ID != w.ID || g.Title != w.Title {
			t.Errorf("Chapter[%d] = %+v, want %+v", i, g, w)
		}
		if math.Abs(g.Start-w.Start) > durTol || math.Abs(g.End-w.End) > durTol {
			t.Errorf("Chapter[%d] times = [%v, %v], want [%v, %v]", i, g.Start, g.End, w.Start, w.End)
		}
	}
}

func assertPtrEqual[T comparable](t *testing.T, name string, got, want *T) {
	t.Helper()
	if (got == nil) != (want == nil) {
		t.Errorf("%s = %v, want %v", name, got, want)
		return
	}
	if got != nil && *got != *want {
		t.Errorf("%s = %v, want %v", name, *got, *want)
	}
}

func encodeFLACPictureBase64(mime string, img []byte) string {
	buf := make([]byte, 0, 32+len(mime)+len(img))
	var tmp [4]byte
	bin.BigEndian.PutUint32(tmp[:], 3) // Cover (front)
	buf = append(buf, tmp[:]...)
	bin.BigEndian.PutUint32(tmp[:], uint32(len(mime)))
	buf = append(buf, tmp[:]...)
	buf = append(buf, mime...)
	bin.BigEndian.PutUint32(tmp[:], 0) // description len
	buf = append(buf, tmp[:]...)
	buf = append(buf, make([]byte, 16)...) // width, height, depth, colors
	bin.BigEndian.PutUint32(tmp[:], uint32(len(img)))
	buf = append(buf, tmp[:]...)
	buf = append(buf, img...)
	return base64.StdEncoding.EncodeToString(buf)
}

func buildSingleOggPage(headerType byte, granule int64, serial, seq uint32, payload []byte) []byte {
	var segs []byte
	rem := len(payload)
	for rem >= 255 {
		segs = append(segs, 255)
		rem -= 255
	}
	segs = append(segs, byte(rem))

	out := make([]byte, 27+len(segs)+len(payload))
	copy(out[0:4], "OggS")
	out[4] = 0
	out[5] = headerType
	bin.LittleEndian.PutUint64(out[6:14], uint64(granule))
	bin.LittleEndian.PutUint32(out[14:18], serial)
	bin.LittleEndian.PutUint32(out[18:22], seq)
	out[26] = byte(len(segs))
	copy(out[27:], segs)
	copy(out[27+len(segs):], payload)
	return out
}
