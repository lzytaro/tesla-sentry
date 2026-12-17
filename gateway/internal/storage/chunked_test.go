package storage

import (
	"bytes"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func buildSyntheticSingleChunkMP4(t *testing.T, samples [][]byte, keyframes []uint32, trailingMoov bool) []byte {
	t.Helper()
	var mdatPayload bytes.Buffer
	for _, s := range samples {
		mdatPayload.Write(s)
	}
	ftyp := makeMP4Box("ftyp", []byte("mp42\x00\x00\x00\x00mp42isom"))

	mvhdBody := make([]byte, 100)
	binary.BigEndian.PutUint32(mvhdBody[12:16], 1000)
	binary.BigEndian.PutUint32(mvhdBody[16:20], uint32(len(samples)*1000))
	mvhd := makeMP4Box("mvhd", mvhdBody)
	tkhd := makeMP4Box("tkhd", make([]byte, 84))

	mdhdBody := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhdBody[12:16], 1000)
	binary.BigEndian.PutUint32(mdhdBody[16:20], uint32(len(samples)*1000))
	mdhd := makeMP4Box("mdhd", mdhdBody)

	hdlrBody := make([]byte, 25)
	copy(hdlrBody[8:12], "vide")
	hdlr := makeMP4Box("hdlr", hdlrBody)

	vmhd := makeMP4Box("vmhd", make([]byte, 12))
	dinf := makeMP4Box("dinf", make([]byte, 16))
	stsd := makeMP4Box("stsd", make([]byte, 24))

	var sttsB bytes.Buffer
	sttsB.Write([]byte{0, 0, 0, 0})
	_ = binary.Write(&sttsB, binary.BigEndian, uint32(1))
	_ = binary.Write(&sttsB, binary.BigEndian, uint32(len(samples)))
	_ = binary.Write(&sttsB, binary.BigEndian, uint32(1000))
	stts := makeMP4Box("stts", sttsB.Bytes())

	var stssB bytes.Buffer
	stssB.Write([]byte{0, 0, 0, 0})
	_ = binary.Write(&stssB, binary.BigEndian, uint32(len(keyframes)))
	for _, kf := range keyframes {
		_ = binary.Write(&stssB, binary.BigEndian, kf)
	}
	stss := makeMP4Box("stss", stssB.Bytes())

	var stscB bytes.Buffer
	stscB.Write([]byte{0, 0, 0, 0})
	_ = binary.Write(&stscB, binary.BigEndian, uint32(1))
	_ = binary.Write(&stscB, binary.BigEndian, uint32(1))
	_ = binary.Write(&stscB, binary.BigEndian, uint32(len(samples)))
	_ = binary.Write(&stscB, binary.BigEndian, uint32(1))
	stsc := makeMP4Box("stsc", stscB.Bytes())

	var stszB bytes.Buffer
	stszB.Write([]byte{0, 0, 0, 0})
	_ = binary.Write(&stszB, binary.BigEndian, uint32(0))
	_ = binary.Write(&stszB, binary.BigEndian, uint32(len(samples)))
	for _, s := range samples {
		_ = binary.Write(&stszB, binary.BigEndian, uint32(len(s)))
	}
	stsz := makeMP4Box("stsz", stszB.Bytes())

	build := func(chunkOff uint32) []byte {
		var stcoB bytes.Buffer
		stcoB.Write([]byte{0, 0, 0, 0})
		_ = binary.Write(&stcoB, binary.BigEndian, uint32(1))
		_ = binary.Write(&stcoB, binary.BigEndian, chunkOff)
		stco := makeMP4Box("stco", stcoB.Bytes())

		stbl := makeMP4Box("stbl", bytes.Join([][]byte{stsd, stts, stss, stsc, stsz, stco}, nil))
		minf := makeMP4Box("minf", bytes.Join([][]byte{vmhd, dinf, stbl}, nil))
		mdia := makeMP4Box("mdia", bytes.Join([][]byte{mdhd, hdlr, minf}, nil))
		trak := makeMP4Box("trak", bytes.Join([][]byte{tkhd, mdia}, nil))
		moov := makeMP4Box("moov", bytes.Join([][]byte{mvhd, trak}, nil))
		mdat := makeMP4Box("mdat", mdatPayload.Bytes())
		if trailingMoov {
			return bytes.Join([][]byte{ftyp, mdat, moov}, nil)
		}
		return bytes.Join([][]byte{ftyp, moov, mdat}, nil)
	}

	if trailingMoov {
		return build(uint32(len(ftyp) + 8))
	}
	draft := build(0)
	mdatOff := uint32(len(draft) - len(mdatPayload.Bytes()))
	return build(mdatOff)
}

func TestBuildChunkedMP4HeaderRewritesSingleChunkToGOPChunks(t *testing.T) {
	samples := [][]byte{
		[]byte("GOP1_KEYFRAME_0001"),
		[]byte("GOP1_PFRAME_0002"),
		[]byte("GOP1_PFRAME_0003"),
		[]byte("GOP2_KEYFRAME_0004"),
		[]byte("GOP2_PFRAME_0005"),
		[]byte("GOP3_KEYFRAME_0006"),
		[]byte("GOP3_PFRAME_0007"),
	}
	keyframes := []uint32{1, 4, 6}

	for _, tc := range []struct {
		name         string
		trailingMoov bool
	}{
		{"faststart_single_chunk", false},
		{"trailing_moov_single_chunk", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			src := filepath.Join(tmp, tc.name+".mp4")
			raw := buildSyntheticSingleChunkMP4(t, samples, keyframes, tc.trailingMoov)
			if err := os.WriteFile(src, raw, 0o644); err != nil {
				t.Fatal(err)
			}

			hdr, err := BuildChunkedMP4Header(src)
			if err != nil {
				t.Fatalf("BuildChunkedMP4Header failed: %v", err)
			}
			if hdr == nil {
				t.Fatalf("expected non-nil chunked header")
			}
			if hdr.ChunkCount != 3 {
				t.Fatalf("expected 3 GOP chunks, got %d", hdr.ChunkCount)
			}

			f, err := os.Open(src)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()

			rs := hdr.NewVirtualReadSeeker(f)
			virtualBytes, err := io.ReadAll(rs)
			if err != nil {
				t.Fatalf("read virtual stream failed: %v", err)
			}
			if int64(len(virtualBytes)) != hdr.TotalSize {
				t.Fatalf("size mismatch: got %d want %d", len(virtualBytes), hdr.TotalSize)
			}

			boxes, err := readTopLevelBoxes(bytes.NewReader(virtualBytes))
			if err != nil || len(boxes) != 3 || boxes[0].typ != "ftyp" || boxes[1].typ != "moov" || boxes[2].typ != "mdat" {
				t.Fatalf("unexpected top-level boxes: %+v err=%v", boxes, err)
			}

			pt, err := parseVideoTrackForPreview(virtualBytes[boxes[1].offset+8 : boxes[1].offset+boxes[1].size])
			if err != nil {
				t.Fatalf("parse rewritten moov failed: %v", err)
			}
			if len(pt.chunkOffsets) != 3 {
				t.Fatalf("expected 3 chunk offsets in stco, got %d", len(pt.chunkOffsets))
			}
			if len(pt.stsz) != len(samples) {
				t.Fatalf("expected %d samples preserved, got %d", len(samples), len(pt.stsz))
			}

			// Verify every single sample offset in the virtual MP4 points to exact original sample bytes!
			offs, err := computeSampleOffsets(pt.stsc, pt.chunkOffsets, pt.stsz)
			if err != nil {
				t.Fatalf("computeSampleOffsets failed: %v", err)
			}
			for i, want := range samples {
				got := virtualBytes[offs[i] : offs[i]+int64(pt.stsz[i])]
				if !bytes.Equal(got, want) {
					t.Fatalf("sample %d mismatch: got %q want %q", i, got, want)
				}
				// Also verify random HTTP Range style Seek + Read directly on virtual ReadSeeker!
				if _, err := rs.Seek(offs[i], io.SeekStart); err != nil {
					t.Fatalf("seek to sample %d failed: %v", i, err)
				}
				buf := make([]byte, len(want))
				if _, err := io.ReadFull(rs, buf); err != nil {
					t.Fatalf("range read sample %d failed: %v", i, err)
				}
				if !bytes.Equal(buf, want) {
					t.Fatalf("range read sample %d mismatch: got %q want %q", i, buf, want)
				}
			}

			// Verify an already-chunked FastStart file returns (nil, nil) as no-op.
			chunkedPath := filepath.Join(tmp, "already-chunked.mp4")
			if err := os.WriteFile(chunkedPath, virtualBytes, 0o644); err != nil {
				t.Fatal(err)
			}
			noopHdr, err := BuildChunkedMP4Header(chunkedPath)
			if err != nil || noopHdr != nil {
				t.Fatalf("expected (nil, nil) for already-chunked FastStart MP4, got hdr=%v err=%v", noopHdr, err)
			}
		})
	}
}

func TestBuildChunkedMP4HeaderHandlesFastStartFreeAndMultiMdat(t *testing.T) {
	samples := [][]byte{
		[]byte("GOP1_KF_SAMPLE_0"),
		[]byte("GOP1_PF_SAMPLE_1"),
		[]byte("GOP1_PF_SAMPLE_2"),
		[]byte("GOP2_KF_SAMPLE_3"),
		[]byte("GOP2_PF_SAMPLE_4"),
		[]byte("GOP3_KF_SAMPLE_5"),
		[]byte("GOP3_PF_SAMPLE_6"),
	}
	keyframes := []uint32{1, 4, 6}

	// Build a multi-mdat Tesla-like raw file:
	// [ftyp][free][mdat(empty 8B)][mdat(samples 0..1)][mdat(samples 2..6)][moov]
	// where sample 2 splits GOP1 across two mdat boxes!
	ftyp := makeMP4Box("ftyp", []byte("mp42\x00\x00\x00\x00mp42isom"))
	freeBox := makeMP4Box("free", []byte("00000000"))
	emptyMdat := makeMP4Box("mdat", nil)
	part1Payload := bytes.Join(samples[:2], nil)
	part2Payload := bytes.Join(samples[2:], nil)
	mdat1 := makeMP4Box("mdat", part1Payload)
	mdat2 := makeMP4Box("mdat", part2Payload)

	prefixBeforeMdat1 := len(ftyp) + len(freeBox) + len(emptyMdat)
	chunk1Off := uint32(prefixBeforeMdat1 + 8)
	chunk2Off := uint32(prefixBeforeMdat1 + len(mdat1) + 8)

	mvhdBody := make([]byte, 100)
	binary.BigEndian.PutUint32(mvhdBody[12:16], 1000)
	binary.BigEndian.PutUint32(mvhdBody[16:20], uint32(len(samples)*1000))
	mvhd := makeMP4Box("mvhd", mvhdBody)
	tkhd := makeMP4Box("tkhd", make([]byte, 84))

	mdhdBody := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhdBody[12:16], 1000)
	binary.BigEndian.PutUint32(mdhdBody[16:20], uint32(len(samples)*1000))
	mdhd := makeMP4Box("mdhd", mdhdBody)

	hdlrBody := make([]byte, 25)
	copy(hdlrBody[8:12], "vide")
	hdlr := makeMP4Box("hdlr", hdlrBody)

	vmhd := makeMP4Box("vmhd", make([]byte, 12))
	dinf := makeMP4Box("dinf", make([]byte, 16))
	stsd := makeMP4Box("stsd", make([]byte, 24))

	var sttsB bytes.Buffer
	sttsB.Write([]byte{0, 0, 0, 0})
	_ = binary.Write(&sttsB, binary.BigEndian, uint32(1))
	_ = binary.Write(&sttsB, binary.BigEndian, uint32(len(samples)))
	_ = binary.Write(&sttsB, binary.BigEndian, uint32(1000))
	stts := makeMP4Box("stts", sttsB.Bytes())

	var stssB bytes.Buffer
	stssB.Write([]byte{0, 0, 0, 0})
	_ = binary.Write(&stssB, binary.BigEndian, uint32(len(keyframes)))
	for _, kf := range keyframes {
		_ = binary.Write(&stssB, binary.BigEndian, kf)
	}
	stss := makeMP4Box("stss", stssB.Bytes())

	// 2 original chunks matching the 2 non-empty mdat boxes (chunk 1 has 2 samples, chunk 2 has 5 samples).
	var stscB bytes.Buffer
	stscB.Write([]byte{0, 0, 0, 0})
	_ = binary.Write(&stscB, binary.BigEndian, uint32(2))
	_ = binary.Write(&stscB, binary.BigEndian, uint32(1))
	_ = binary.Write(&stscB, binary.BigEndian, uint32(2))
	_ = binary.Write(&stscB, binary.BigEndian, uint32(1))
	_ = binary.Write(&stscB, binary.BigEndian, uint32(2))
	_ = binary.Write(&stscB, binary.BigEndian, uint32(5))
	_ = binary.Write(&stscB, binary.BigEndian, uint32(1))
	stsc := makeMP4Box("stsc", stscB.Bytes())

	var stszB bytes.Buffer
	stszB.Write([]byte{0, 0, 0, 0})
	_ = binary.Write(&stszB, binary.BigEndian, uint32(0))
	_ = binary.Write(&stszB, binary.BigEndian, uint32(len(samples)))
	for _, s := range samples {
		_ = binary.Write(&stszB, binary.BigEndian, uint32(len(s)))
	}
	stsz := makeMP4Box("stsz", stszB.Bytes())

	var stcoB bytes.Buffer
	stcoB.Write([]byte{0, 0, 0, 0})
	_ = binary.Write(&stcoB, binary.BigEndian, uint32(2))
	_ = binary.Write(&stcoB, binary.BigEndian, chunk1Off)
	_ = binary.Write(&stcoB, binary.BigEndian, chunk2Off)
	stco := makeMP4Box("stco", stcoB.Bytes())

	stbl := makeMP4Box("stbl", bytes.Join([][]byte{stsd, stts, stss, stsc, stsz, stco}, nil))
	minf := makeMP4Box("minf", bytes.Join([][]byte{vmhd, dinf, stbl}, nil))
	mdia := makeMP4Box("mdia", bytes.Join([][]byte{mdhd, hdlr, minf}, nil))
	trak := makeMP4Box("trak", bytes.Join([][]byte{tkhd, mdia}, nil))
	moov := makeMP4Box("moov", bytes.Join([][]byte{mvhd, trak}, nil))

	raw := bytes.Join([][]byte{ftyp, freeBox, emptyMdat, mdat1, mdat2, moov}, nil)

	tmp := t.TempDir()
	rawPath := filepath.Join(tmp, "tesla-multimdat-raw.mp4")
	if err := os.WriteFile(rawPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	// Also produce CopyMP4FastStart version: [ftyp][free][moov][mdat(empty)][mdat1][mdat2]!
	fastPath := filepath.Join(tmp, "tesla-multimdat-faststart.mp4")
	if err := CopyMP4FastStart(rawPath, fastPath); err != nil {
		t.Fatalf("CopyMP4FastStart failed: %v", err)
	}

	for _, tc := range []struct {
		name string
		path string
	}{
		{"raw_trailing_moov_multi_mdat", rawPath},
		{"copy_faststart_free_before_moov_multi_mdat", fastPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hdr, err := BuildChunkedMP4Header(tc.path)
			if err != nil {
				t.Fatalf("BuildChunkedMP4Header failed: %v", err)
			}
			if hdr == nil {
				t.Fatalf("expected non-nil chunked header")
			}
			// 3 GOP keyframes + 1 split across mdat1/mdat2 boundary at sample 2 = 4 chunks!
			if hdr.ChunkCount != 4 {
				t.Fatalf("expected 4 chunks (3 keyframes + 1 mdat boundary split), got %d", hdr.ChunkCount)
			}

			f, err := os.Open(tc.path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()

			rs := hdr.NewVirtualReadSeeker(f)
			virtualBytes, err := io.ReadAll(rs)
			if err != nil {
				t.Fatalf("read virtual stream failed: %v", err)
			}

			boxes, err := readTopLevelBoxes(bytes.NewReader(virtualBytes))
			if err != nil || len(boxes) < 3 || boxes[0].typ != "ftyp" || boxes[1].typ != "moov" {
				t.Fatalf("unexpected top-level boxes: %+v err=%v", boxes, err)
			}
			pt, err := parseVideoTrackForPreview(virtualBytes[boxes[1].offset+8 : boxes[1].offset+boxes[1].size])
			if err != nil {
				t.Fatalf("parse rewritten moov failed: %v", err)
			}
			offs, err := computeSampleOffsets(pt.stsc, pt.chunkOffsets, pt.stsz)
			if err != nil {
				t.Fatalf("computeSampleOffsets failed: %v", err)
			}
			for i, want := range samples {
				got := virtualBytes[offs[i] : offs[i]+int64(pt.stsz[i])]
				if !bytes.Equal(got, want) {
					t.Fatalf("sample %d mismatch: got %q want %q", i, got, want)
				}
			}
		})
	}
}
