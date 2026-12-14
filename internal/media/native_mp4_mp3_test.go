package media

import (
	"bytes"
	"context"
	bin "encoding/binary"
	"math"
	"os"
	"path/filepath"
	"testing"

	"monstrobook/internal/testassert"
)

func openForProbe(t *testing.T, path string) (*os.File, int64) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	t.Cleanup(func() { _ = f.Close() })
	st, err := f.Stat()
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return f, st.Size()
}

func assertProbeMatchesFFprobe(t *testing.T, got, want *AudioProbe, durationTol float64, bitrateTol float64) {
	t.Helper()
	if got == nil {
		t.Fatal("native probe returned nil")
	}
	if want == nil {
		t.Fatal("ffprobe returned nil")
	}
	if got.Format != want.Format {
		t.Errorf("Format = %q, want %q", got.Format, want.Format)
	}
	if math.Abs(got.Duration-want.Duration) > durationTol {
		t.Errorf("Duration = %v, want %v (tol %v)", got.Duration, want.Duration, durationTol)
	}
	assertPtrString(t, "Codec", got.Codec, want.Codec)
	assertPtrString(t, "TimeBase", got.TimeBase, want.TimeBase)
	assertPtrInt64(t, "Channels", got.Channels, want.Channels)
	assertPtrString(t, "ChannelLayout", got.ChannelLayout, want.ChannelLayout)
	assertPtrString(t, "Language", got.Language, want.Language)
	assertPtrString(t, "EmbeddedCoverArt", got.EmbeddedCoverArt, want.EmbeddedCoverArt)
	assertPtrInt64(t, "TrackNumFromMeta", got.TrackNumFromMeta, want.TrackNumFromMeta)
	assertPtrInt64(t, "DiscNumFromMeta", got.DiscNumFromMeta, want.DiscNumFromMeta)

	if want.BitRate != nil {
		if got.BitRate == nil {
			t.Errorf("BitRate = nil, want ~%d", *want.BitRate)
		} else if bitrateTol == 0 {
			if *got.BitRate != *want.BitRate {
				t.Errorf("BitRate = %d, want %d", *got.BitRate, *want.BitRate)
			}
		} else {
			diff := math.Abs(float64(*got.BitRate-*want.BitRate)) / float64(*want.BitRate)
			if diff > bitrateTol {
				t.Errorf("BitRate = %d, want %d (rel diff %.3f > %.3f)", *got.BitRate, *want.BitRate, diff, bitrateTol)
			}
		}
	}

	if got.MetaTags != want.MetaTags {
		t.Errorf("MetaTags =\n  %+v\nwant:\n  %+v", got.MetaTags, want.MetaTags)
	}

	if len(got.Chapters) != len(want.Chapters) {
		t.Fatalf("len(Chapters) = %d, want %d", len(got.Chapters), len(want.Chapters))
	}
	for i := range want.Chapters {
		gc, wc := got.Chapters[i], want.Chapters[i]
		if gc.ID != wc.ID || gc.Title != wc.Title || math.Abs(gc.Start-wc.Start) > 0.02 || math.Abs(gc.End-wc.End) > 0.02 {
			t.Errorf("Chapter[%d] = %+v, want %+v", i, gc, wc)
		}
	}
}

func assertPtrString(t *testing.T, name string, got, want *string) {
	t.Helper()
	if (got == nil) != (want == nil) {
		t.Errorf("%s = %v, want %v", name, ptrStrVal(got), ptrStrVal(want))
		return
	}
	if got != nil && *got != *want {
		t.Errorf("%s = %q, want %q", name, *got, *want)
	}
}

func assertPtrInt64(t *testing.T, name string, got, want *int64) {
	t.Helper()
	if (got == nil) != (want == nil) {
		t.Errorf("%s = %v, want %v", name, got, want)
		return
	}
	if got != nil && *got != *want {
		t.Errorf("%s = %d, want %d", name, *got, *want)
	}
}

func ptrStrVal(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func generateTestCover(t *testing.T, dir, name string) (string, []byte) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := Run(context.Background(), "-y", "-f", "lavfi", "-i", "color=c=blue:s=32x32:d=1", "-frames:v", "1", p); err != nil {
		t.Fatalf("ffmpeg cover %s: %v", name, err)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read cover %s: %v", name, err)
	}
	return p, b
}

func writeFFMetadata(t *testing.T, dir string) string {
	t.Helper()
	meta := `;FFMETADATA1
title=The Great Book
artist=Jane Author
album=Book Album
album_artist=Jane Author
composer=Bob Narrator
date=2024
genre=Audiobook
comment=Test Comment
description=Test Description
track=2/10
disc=1/3
series=Chronicles
series-part=4
ASIN=B001TEST99

[CHAPTER]
TIMEBASE=1/1000
START=0
END=1500
title=Chapter One

[CHAPTER]
TIMEBASE=1/1000
START=1500
END=3000
title=Chapter Two
`
	p := filepath.Join(dir, "ffmeta.txt")
	testassert.NoError(t, os.WriteFile(p, []byte(meta), 0o600))
	return p
}

func TestProbeAndCoverM4BMatchesFFprobe(t *testing.T) {
	if !FFmpegAvailable() {
		t.Skip("ffmpeg not available")
	}
	ctx := context.Background()
	dir := t.TempDir()
	coverPath, coverBytes := generateTestCover(t, dir, "cover.jpg")
	metaPath := writeFFMetadata(t, dir)

	m4bPath := filepath.Join(dir, "book.m4b")
	if err := Run(ctx,
		"-y", "-f", "lavfi", "-i", "sine=frequency=440:duration=3",
		"-i", coverPath, "-i", metaPath,
		"-map", "0:a", "-map", "1:v", "-map_metadata", "2", "-map_chapters", "2",
		"-c:a", "aac", "-b:a", "64k", "-ac", "2",
		"-c:v", "copy", "-disposition:v:0", "attached_pic",
		"-metadata:s:a:0", "language=eng",
		m4bPath,
	); err != nil {
		t.Fatalf("ffmpeg m4b: %v", err)
	}

	want, err := ProbeAudio(ctx, m4bPath)
	if err != nil {
		t.Fatalf("ProbeAudio: %v", err)
	}

	f, size := openForProbe(t, m4bPath)
	got, ok := probeMP4(f, size)
	if !ok {
		t.Fatal("probeMP4 returned ok=false")
	}

	assertProbeMatchesFFprobe(t, got, want, 0.05, 0.02)

	extData, extCodec, extOK := extractCoverMP4(f, size)
	if !extOK {
		t.Fatal("extractCoverMP4 returned ok=false")
	}
	if extCodec != "mjpeg" {
		t.Errorf("extractCoverMP4 codec = %q, want mjpeg", extCodec)
	}
	if !bytes.Equal(extData, coverBytes) {
		t.Errorf("extractCoverMP4 bytes len=%d differ from original len=%d", len(extData), len(coverBytes))
	}
}

func TestProbeM4BMonoPNGCover(t *testing.T) {
	if !FFmpegAvailable() {
		t.Skip("ffmpeg not available")
	}
	ctx := context.Background()
	dir := t.TempDir()
	coverPath, coverBytes := generateTestCover(t, dir, "cover.png")

	m4bPath := filepath.Join(dir, "mono.m4b")
	if err := Run(ctx,
		"-y", "-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-i", coverPath,
		"-map", "0:a", "-map", "1:v",
		"-c:a", "aac", "-b:a", "48k", "-ac", "1",
		"-c:v", "copy", "-disposition:v:0", "attached_pic",
		m4bPath,
	); err != nil {
		t.Fatalf("ffmpeg mono m4b: %v", err)
	}

	want, err := ProbeAudio(ctx, m4bPath)
	if err != nil {
		t.Fatalf("ProbeAudio: %v", err)
	}

	f, size := openForProbe(t, m4bPath)
	got, ok := probeMP4(f, size)
	if !ok {
		t.Fatal("probeMP4 returned ok=false")
	}
	assertProbeMatchesFFprobe(t, got, want, 0.05, 0.02)

	extData, extCodec, extOK := extractCoverMP4(f, size)
	if !extOK || extCodec != "png" || !bytes.Equal(extData, coverBytes) {
		t.Fatalf("extractCoverMP4 = (%d bytes, %q, %v), want (%d bytes, png, true)", len(extData), extCodec, extOK, len(coverBytes))
	}
}

func TestProbeAndCoverMP3CBRAndVBRMatchesFFprobe(t *testing.T) {
	if !FFmpegAvailable() {
		t.Skip("ffmpeg not available")
	}
	ctx := context.Background()
	dir := t.TempDir()
	jpgPath, jpgBytes := generateTestCover(t, dir, "cover.jpg")
	pngPath, pngBytes := generateTestCover(t, dir, "cover.png")
	metaPath := writeFFMetadata(t, dir)

	cases := []struct {
		name      string
		args      []string
		coverPath string
		coverData []byte
		wantCodec string
	}{
		{
			name:      "cbr_with_info_id3v23_jpg",
			args:      []string{"-b:a", "128k", "-ac", "1", "-id3v2_version", "3"},
			coverPath: jpgPath,
			coverData: jpgBytes,
			wantCodec: "mjpeg",
		},
		{
			name:      "cbr_headerless_id3v24_jpg",
			args:      []string{"-b:a", "128k", "-ac", "2", "-write_xing", "0", "-id3v2_version", "4"},
			coverPath: jpgPath,
			coverData: jpgBytes,
			wantCodec: "mjpeg",
		},
		{
			name:      "vbr_xing_id3v24_png",
			args:      []string{"-q:a", "4", "-ac", "2", "-id3v2_version", "4"},
			coverPath: pngPath,
			coverData: pngBytes,
			wantCodec: "png",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mp3Path := filepath.Join(dir, tc.name+".mp3")
			ffArgs := []string{
				"-y", "-f", "lavfi", "-i", "sine=frequency=440:duration=3",
				"-i", tc.coverPath, "-i", metaPath,
				"-map", "0:a", "-map", "1:v", "-map_metadata", "2", "-map_chapters", "2",
				"-c:a", "libmp3lame",
			}
			ffArgs = append(ffArgs, tc.args...)
			ffArgs = append(ffArgs, "-c:v", "copy", mp3Path)
			if err := Run(ctx, ffArgs...); err != nil {
				t.Fatalf("ffmpeg %s: %v", tc.name, err)
			}

			want, err := ProbeAudio(ctx, mp3Path)
			if err != nil {
				t.Fatalf("ProbeAudio: %v", err)
			}

			f, size := openForProbe(t, mp3Path)
			got, ok := probeMP3(f, size)
			if !ok {
				t.Fatal("probeMP3 returned ok=false")
			}
			// Xing/Info frame count includes LAME encoder delay/padding (~30ms).
			assertProbeMatchesFFprobe(t, got, want, 0.08, 0.03)

			extData, extCodec, extOK := extractCoverMP3(f, size)
			if !extOK {
				t.Fatal("extractCoverMP3 returned ok=false")
			}
			if extCodec != tc.wantCodec {
				t.Errorf("extractCoverMP3 codec = %q, want %q", extCodec, tc.wantCodec)
			}
			if !bytes.Equal(extData, tc.coverData) {
				t.Errorf("extractCoverMP3 bytes len=%d differ from original len=%d", len(extData), len(tc.coverData))
			}
		})
	}
}

func TestNativeMP4FreeformTagsAndNeroChapters(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "synthetic.m4b")

	// Build minimal valid MP4 with ftyp + mdat + moov (mvhd + soun trak + udta(meta/ilst/---- + chpl)).
	ftyp := makeMP4Box("ftyp", []byte("M4A \x00\x00\x02\x00M4A isom"))
	mdat := makeMP4Box("mdat", make([]byte, 64))

	mvhdPayload := make([]byte, 100)
	bin.BigEndian.PutUint32(mvhdPayload[12:16], 1000) // timescale
	bin.BigEndian.PutUint32(mvhdPayload[16:20], 5000) // duration = 5s
	mvhd := makeMP4Box("mvhd", mvhdPayload)

	tkhdPayload := make([]byte, 84)
	tkhdPayload[3] = 1
	bin.BigEndian.PutUint32(tkhdPayload[12:16], 1)
	tkhd := makeMP4Box("tkhd", tkhdPayload)

	mdhdPayload := make([]byte, 24)
	bin.BigEndian.PutUint32(mdhdPayload[12:16], 44100)
	bin.BigEndian.PutUint32(mdhdPayload[16:20], 220500) // 5.0s
	bin.BigEndian.PutUint16(mdhdPayload[20:22], 0x15C7) // "eng"
	mdhd := makeMP4Box("mdhd", mdhdPayload)

	hdlrPayload := make([]byte, 24)
	copy(hdlrPayload[8:12], "soun")
	hdlr := makeMP4Box("hdlr", hdlrPayload)

	esdsBody := []byte{
		0x00, 0x00, 0x00, 0x00, // FullBox
		0x03, 18, 0x00, 0x01, 0x00,
		0x04, 13, 0x40, 0x15, 0x00, 0x00, 0x00,
		0x00, 0x01, 0xF4, 0x00, // maxBitrate 128000
		0x00, 0x00, 0xFA, 0x00, // avgBitrate 64000
	}
	esds := makeMP4Box("esds", esdsBody)

	mp4aHeader := make([]byte, 28)
	bin.BigEndian.PutUint16(mp4aHeader[16:18], 1) // 1 channel -> mono
	mp4a := makeMP4Box("mp4a", append(mp4aHeader, esds...))

	stsdPayload := make([]byte, 8)
	bin.BigEndian.PutUint32(stsdPayload[4:8], 1)
	stsd := makeMP4Box("stsd", append(stsdPayload, mp4a...))

	stbl := makeMP4Box("stbl", stsd)
	minf := makeMP4Box("minf", stbl)
	mdia := makeMP4Box("mdia", concatBytes(mdhd, hdlr, minf))
	trak := makeMP4Box("trak", concatBytes(tkhd, mdia))

	meanBox := makeMP4Box("mean", append([]byte{0, 0, 0, 0}, []byte("com.apple.iTunes")...))
	nameBox := makeMP4Box("name", append([]byte{0, 0, 0, 0}, []byte("SERIES")...))
	dataVal := makeMP4Box("data", append([]byte{0, 0, 0, 1, 0, 0, 0, 0}, []byte("Dune Saga")...))
	freeform := makeMP4Box("----", concatBytes(meanBox, nameBox, dataVal))

	titleData := makeMP4Box("data", append([]byte{0, 0, 0, 1, 0, 0, 0, 0}, []byte("Dune")...))
	titleAtom := makeMP4Box("\xa9nam", titleData)

	ilst := makeMP4Box("ilst", concatBytes(titleAtom, freeform))
	meta := makeMP4Box("meta", append([]byte{0, 0, 0, 0}, ilst...))

	// Nero chpl v1 with 2 chapters: 0s and 2.5s.
	var chplBuf bytes.Buffer
	chplBuf.Write([]byte{1, 0, 0, 0, 0, 0, 0, 0, 2})
	_ = bin.Write(&chplBuf, bin.BigEndian, uint64(0))
	chplBuf.WriteByte(5)
	chplBuf.WriteString("Intro")
	_ = bin.Write(&chplBuf, bin.BigEndian, uint64(25000000)) // 2.5s
	chplBuf.WriteByte(4)
	chplBuf.WriteString("Main")
	chpl := makeMP4Box("chpl", chplBuf.Bytes())

	udta := makeMP4Box("udta", concatBytes(meta, chpl))
	moov := makeMP4Box("moov", concatBytes(mvhd, trak, udta))

	testassert.NoError(t, os.WriteFile(path, concatBytes(ftyp, mdat, moov), 0o600))

	f, size := openForProbe(t, path)
	got, ok := probeMP4(f, size)
	if !ok {
		t.Fatal("probeMP4 failed on synthetic MP4")
	}
	if got.MetaTags.Title != "Dune" || got.MetaTags.Series != "Dune Saga" {
		t.Errorf("MetaTags = %+v", got.MetaTags)
	}
	if got.BitRate == nil || *got.BitRate != 64000 {
		var br int64
		if got.BitRate != nil {
			br = *got.BitRate
		}
		t.Errorf("BitRate = %v (%d), want 64000", got.BitRate, br)
	}
	if got.ChannelLayout == nil || *got.ChannelLayout != "mono" {
		t.Errorf("ChannelLayout = %v, want mono", got.ChannelLayout)
	}
	if got.Language == nil || *got.Language != "eng" {
		t.Errorf("Language = %v, want eng", got.Language)
	}
	if len(got.Chapters) != 2 || got.Chapters[0].Title != "Intro" || got.Chapters[0].End != 2.5 || got.Chapters[1].Title != "Main" || got.Chapters[1].End != 5.0 {
		t.Errorf("Chapters = %+v", got.Chapters)
	}
}

func TestNativeMP4LargesizeAndSizeZeroBoxes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "large64.m4b")

	ftyp := makeMP4Box("ftyp", []byte("M4A \x00\x00\x02\x00M4A isom"))
	// 64-bit largesize box (size==1) for mdat
	mdat := make([]byte, 16+32)
	bin.BigEndian.PutUint32(mdat[0:4], 1)
	copy(mdat[4:8], "mdat")
	bin.BigEndian.PutUint64(mdat[8:16], uint64(len(mdat)))

	mvhdPayload := make([]byte, 100)
	bin.BigEndian.PutUint32(mvhdPayload[12:16], 1000)
	bin.BigEndian.PutUint32(mvhdPayload[16:20], 4000)
	mvhd := makeMP4Box("mvhd", mvhdPayload)

	tkhdPayload := make([]byte, 84)
	tkhdPayload[3] = 1
	bin.BigEndian.PutUint32(tkhdPayload[12:16], 1)
	tkhd := makeMP4Box("tkhd", tkhdPayload)

	hdlrPayload := make([]byte, 24)
	copy(hdlrPayload[8:12], "soun")
	hdlr := makeMP4Box("hdlr", hdlrPayload)

	mdhdPayload := make([]byte, 24)
	bin.BigEndian.PutUint32(mdhdPayload[12:16], 48000)
	bin.BigEndian.PutUint32(mdhdPayload[16:20], 192000) // 4s
	mdhd := makeMP4Box("mdhd", mdhdPayload)

	opusHdr := make([]byte, 28)
	bin.BigEndian.PutUint16(opusHdr[16:18], 2)
	opusEntry := makeMP4Box("Opus", opusHdr)
	stsdPayload := make([]byte, 8)
	bin.BigEndian.PutUint32(stsdPayload[4:8], 1)
	stsd := makeMP4Box("stsd", append(stsdPayload, opusEntry...))
	minf := makeMP4Box("minf", makeMP4Box("stbl", stsd))
	mdia := makeMP4Box("mdia", concatBytes(mdhd, hdlr, minf))
	trak := makeMP4Box("trak", concatBytes(tkhd, mdia))

	// size==0 moov box extending to EOF
	moovBody := concatBytes(mvhd, trak)
	moov := make([]byte, 8+len(moovBody))
	bin.BigEndian.PutUint32(moov[0:4], 0)
	copy(moov[4:8], "moov")
	copy(moov[8:], moovBody)

	testassert.NoError(t, os.WriteFile(path, concatBytes(ftyp, mdat, moov), 0o600))
	f, size := openForProbe(t, path)
	got, ok := probeMP4(f, size)
	if !ok {
		t.Fatal("probeMP4 failed on size==1 / size==0 boxes")
	}
	if got.Codec == nil || *got.Codec != "opus" {
		t.Errorf("Codec = %v, want opus", got.Codec)
	}
	if got.Duration != 4.0 {
		t.Errorf("Duration = %v, want 4.0", got.Duration)
	}
	if got.ChannelLayout == nil || *got.ChannelLayout != "stereo" {
		t.Errorf("ChannelLayout = %v, want stereo", got.ChannelLayout)
	}
}

func TestNativeMP3UTF16AndVBRI(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "utf16_vbri.mp3")

	// UTF-16LE with BOM in TIT2 (enc=1), UTF-16BE without BOM in TPE1 (enc=2)
	tit2Payload := []byte{
		0x01, 0xFF, 0xFE,
		'H', 0, 'i', 0,
	}
	tpe1Payload := []byte{
		0x02,
		0, 'B', 0, 'o', 0, 'b',
	}
	tit2 := makeID3v23Frame("TIT2", tit2Payload)
	tpe1 := makeID3v23Frame("TPE1", tpe1Payload)
	tagBody := concatBytes(tit2, tpe1)
	id3Hdr := []byte{'I', 'D', '3', 3, 0, 0}
	id3Hdr = append(id3Hdr, encodeSyncsafe32(uint32(len(tagBody)))...)

	// MPEG1 Layer III, 128 kbps, 44100 Hz, stereo (417 bytes/frame) with VBRI at offset 36
	frame := make([]byte, 417)
	copy(frame, []byte{0xFF, 0xFB, 0x90, 0x00})
	copy(frame[36:40], "VBRI")
	bin.BigEndian.PutUint32(frame[36+10:36+14], 41700) // bytes
	bin.BigEndian.PutUint32(frame[36+14:36+18], 100)   // frames -> 100*1152/44100 = 2.61224s

	testassert.NoError(t, os.WriteFile(path, concatBytes(id3Hdr, tagBody, frame), 0o600))
	f, size := openForProbe(t, path)
	got, ok := probeMP3(f, size)
	if !ok {
		t.Fatal("probeMP3 failed on UTF-16 + VBRI")
	}
	if got.MetaTags.Title != "Hi" || got.MetaTags.Artist != "Bob" {
		t.Errorf("MetaTags = %+v, want Title=Hi Artist=Bob", got.MetaTags)
	}
	wantDur := 100.0 * 1152.0 / 44100.0
	if math.Abs(got.Duration-wantDur) > 1e-6 {
		t.Errorf("Duration = %v, want %v", got.Duration, wantDur)
	}
}

func TestNativeMP3ID3v22ID3v1AndHeaderlessVBRReject(t *testing.T) {
	dir := t.TempDir()

	// 1. ID3v2.2 with TT2 + PIC + trailing ID3v1 fallback + 4 CBR frames.
	tt2Payload := append([]byte{0x00}, []byte("V22 Title")...) // ISO-8859-1
	tt2 := makeID3v22Frame("TT2", tt2Payload)
	jpgStub := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10}
	picPayload := concatBytes([]byte{0x00}, []byte("JPG"), []byte{0x03, 0x00}, jpgStub)
	pic := makeID3v22Frame("PIC", picPayload)
	tagBody := concatBytes(tt2, pic)

	id3Hdr := []byte{'I', 'D', '3', 2, 0, 0}
	id3Hdr = append(id3Hdr, encodeSyncsafe32(uint32(len(tagBody)))...)

	// MPEG1 Layer III, 128 kbps, 44100 Hz, mono (417 bytes/frame).
	cbrHdr := []byte{0xFF, 0xFB, 0x90, 0xC0}
	frame := make([]byte, 417)
	copy(frame, cbrHdr)
	frames := bytes.Repeat(frame, 5)

	id3v1 := make([]byte, 128)
	copy(id3v1[0:3], "TAG")
	copy(id3v1[3:33], "Should Not Override TT2")
	copy(id3v1[33:63], "V1 Artist")
	copy(id3v1[93:97], "1999")
	id3v1[125] = 0
	id3v1[126] = 7
	id3v1[127] = 17 // Rock

	mp3Path := filepath.Join(dir, "v22_v1.mp3")
	testassert.NoError(t, os.WriteFile(mp3Path, concatBytes(id3Hdr, tagBody, frames, id3v1), 0o600))

	f, size := openForProbe(t, mp3Path)
	got, ok := probeMP3(f, size)
	if !ok {
		t.Fatal("probeMP3 failed on ID3v2.2 + ID3v1 CBR file")
	}
	if got.MetaTags.Title != "V22 Title" || got.MetaTags.Artist != "V1 Artist" || got.MetaTags.Date != "1999" || got.MetaTags.Genre != "Rock" {
		t.Errorf("MetaTags = %+v", got.MetaTags)
	}
	if got.TrackNumFromMeta == nil || *got.TrackNumFromMeta != 7 {
		t.Errorf("TrackNumFromMeta = %v, want 7", got.TrackNumFromMeta)
	}
	if got.EmbeddedCoverArt == nil || *got.EmbeddedCoverArt != "mjpeg" {
		t.Errorf("EmbeddedCoverArt = %v, want mjpeg", got.EmbeddedCoverArt)
	}
	covData, covCodec, covOK := extractCoverMP3(f, size)
	if !covOK || covCodec != "mjpeg" || !bytes.Equal(covData, jpgStub) {
		t.Errorf("extractCoverMP3 = (%x, %q, %v), want (%x, mjpeg, true)", covData, covCodec, covOK, jpgStub)
	}

	// 2. Headerless VBR: frame 0 at 128kbps (417 bytes), frame 1 at 192kbps (626 bytes) -> must return ok=false.
	f0 := make([]byte, 417)
	copy(f0, []byte{0xFF, 0xFB, 0x90, 0x00})
	f1 := make([]byte, 626)
	copy(f1, []byte{0xFF, 0xFB, 0xB0, 0x00})
	vbrPath := filepath.Join(dir, "headerless_vbr.mp3")
	testassert.NoError(t, os.WriteFile(vbrPath, concatBytes(f0, f1, f0, f1), 0o600))
	vf, vsize := openForProbe(t, vbrPath)
	if res, vok := probeMP3(vf, vsize); vok || res != nil {
		t.Fatalf("headerless VBR probeMP3 = (%+v, %v), want (nil, false)", res, vok)
	}
}

func TestNativeProbeRejectsInvalidFiles(t *testing.T) {
	dir := t.TempDir()

	// Empty file
	emptyPath := filepath.Join(dir, "empty")
	testassert.NoError(t, os.WriteFile(emptyPath, nil, 0o600))
	ef, esz := openForProbe(t, emptyPath)
	if res, ok := probeMP4(ef, esz); ok || res != nil {
		t.Errorf("empty MP4 = (%+v, %v), want (nil, false)", res, ok)
	}
	if res, ok := probeMP3(ef, esz); ok || res != nil {
		t.Errorf("empty MP3 = (%+v, %v), want (nil, false)", res, ok)
	}
	if _, _, ok := extractCoverMP4(ef, esz); ok {
		t.Error("empty extractCoverMP4 = true, want false")
	}
	if _, _, ok := extractCoverMP3(ef, esz); ok {
		t.Error("empty extractCoverMP3 = true, want false")
	}

	// Plain text file
	textPath := filepath.Join(dir, "notaudio.txt")
	testassert.NoError(t, os.WriteFile(textPath, []byte("hello world not an audio file at all"), 0o600))
	tf, tsz := openForProbe(t, textPath)
	if res, ok := probeMP4(tf, tsz); ok || res != nil {
		t.Errorf("text MP4 = (%+v, %v), want (nil, false)", res, ok)
	}
	if res, ok := probeMP3(tf, tsz); ok || res != nil {
		t.Errorf("text MP3 = (%+v, %v), want (nil, false)", res, ok)
	}

	// MP4 without audio track (video-only)
	ftyp := makeMP4Box("ftyp", []byte("isom\x00\x00\x02\x00isom"))
	hdlrPayload := make([]byte, 24)
	copy(hdlrPayload[8:12], "vide")
	mdia := makeMP4Box("mdia", makeMP4Box("hdlr", hdlrPayload))
	moov := makeMP4Box("moov", makeMP4Box("trak", mdia))
	vidOnly := filepath.Join(dir, "video.mp4")
	testassert.NoError(t, os.WriteFile(vidOnly, concatBytes(ftyp, moov), 0o600))
	vof, vosz := openForProbe(t, vidOnly)
	if res, ok := probeMP4(vof, vosz); ok || res != nil {
		t.Errorf("video-only MP4 = (%+v, %v), want (nil, false)", res, ok)
	}
}

func makeMP4Box(typ string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	bin.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], payload)
	return out
}

func makeID3v22Frame(id string, payload []byte) []byte {
	out := make([]byte, 6+len(payload))
	copy(out[0:3], id)
	sz := len(payload)
	out[3] = byte(sz >> 16)
	out[4] = byte(sz >> 8)
	out[5] = byte(sz)
	copy(out[6:], payload)
	return out
}

func makeID3v23Frame(id string, payload []byte) []byte {
	out := make([]byte, 10+len(payload))
	copy(out[0:4], id)
	bin.BigEndian.PutUint32(out[4:8], uint32(len(payload)))
	copy(out[10:], payload)
	return out
}

func encodeSyncsafe32(v uint32) []byte {
	return []byte{
		byte((v >> 21) & 0x7F),
		byte((v >> 14) & 0x7F),
		byte((v >> 7) & 0x7F),
		byte(v & 0x7F),
	}
}

func concatBytes(parts ...[]byte) []byte {
	total := 0
	for _, p := range parts {
		total += len(p)
	}
	out := make([]byte, 0, total)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}
