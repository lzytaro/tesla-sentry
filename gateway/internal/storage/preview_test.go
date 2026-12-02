package storage

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestBuildPreviewMP4ExtractsKeyframesPreservingDuration(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "tesla-full.mp4")

	// Construct a valid synthetic MP4 with 6 samples (2 keyframes: sample #1 and sample #4)
	// stored in a single chunk (stco count=1, matching Tesla's real MP4 structure!).
	samples := [][]byte{
		[]byte("KEYFRAME_ONE_DATA_AAA"),
		[]byte("PFRAME_2"),
		[]byte("PFRAME_3"),
		[]byte("KEYFRAME_TWO_DATA_BBB"),
		[]byte("PFRAME_5"),
		[]byte("PFRAME_6"),
	}
	var mdatPayload bytes.Buffer
	for _, s := range samples {
		mdatPayload.Write(s)
	}

	ftyp := makeMP4Box("ftyp", []byte("mp42\x00\x00\x00\x00mp42isom"))

	// mvhd (version 0, timescale=1000, duration=6000)
	mvhdBody := make([]byte, 100)
	binary.BigEndian.PutUint32(mvhdBody[12:16], 1000)
	binary.BigEndian.PutUint32(mvhdBody[16:20], 6000)
	mvhd := makeMP4Box("mvhd", mvhdBody)

	// tkhd (version 0)
	tkhd := makeMP4Box("tkhd", make([]byte, 84))

	// mdhd (version 0, timescale=1000, duration=6000)
	mdhdBody := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhdBody[12:16], 1000)
	binary.BigEndian.PutUint32(mdhdBody[16:20], 6000)
	mdhd := makeMP4Box("mdhd", mdhdBody)

	// hdlr ("vide")
	hdlrBody := make([]byte, 25)
	copy(hdlrBody[8:12], "vide")
	hdlr := makeMP4Box("hdlr", hdlrBody)

	vmhd := makeMP4Box("vmhd", make([]byte, 12))
	dinf := makeMP4Box("dinf", make([]byte, 16))
	stsd := makeMP4Box("stsd", make([]byte, 24))

	// stts: 6 samples * 1000 ticks each
	var sttsB bytes.Buffer
	sttsB.Write([]byte{0, 0, 0, 0})
	_ = binary.Write(&sttsB, binary.BigEndian, uint32(1))
	_ = binary.Write(&sttsB, binary.BigEndian, uint32(6))
	_ = binary.Write(&sttsB, binary.BigEndian, uint32(1000))
	stts := makeMP4Box("stts", sttsB.Bytes())

	// stss: keyframes at 1-based sample #1 and #4
	var stssB bytes.Buffer
	stssB.Write([]byte{0, 0, 0, 0})
	_ = binary.Write(&stssB, binary.BigEndian, uint32(2))
	_ = binary.Write(&stssB, binary.BigEndian, uint32(1))
	_ = binary.Write(&stssB, binary.BigEndian, uint32(4))
	stss := makeMP4Box("stss", stssB.Bytes())

	// stsc: 1 chunk with 6 samples (just like Tesla!)
	var stscB bytes.Buffer
	stscB.Write([]byte{0, 0, 0, 0})
	_ = binary.Write(&stscB, binary.BigEndian, uint32(1))
	_ = binary.Write(&stscB, binary.BigEndian, uint32(1))
	_ = binary.Write(&stscB, binary.BigEndian, uint32(6))
	_ = binary.Write(&stscB, binary.BigEndian, uint32(1))
	stsc := makeMP4Box("stsc", stscB.Bytes())

	// stsz: exact sample sizes
	var stszB bytes.Buffer
	stszB.Write([]byte{0, 0, 0, 0})
	_ = binary.Write(&stszB, binary.BigEndian, uint32(0))
	_ = binary.Write(&stszB, binary.BigEndian, uint32(len(samples)))
	for _, s := range samples {
		_ = binary.Write(&stszB, binary.BigEndian, uint32(len(s)))
	}
	stsz := makeMP4Box("stsz", stszB.Bytes())

	// stco: 1 chunk pointing to mdat payload
	buildFull := func(chunkOff uint32) []byte {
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
		return bytes.Join([][]byte{ftyp, moov, mdat}, nil)
	}

	draft := buildFull(0)
	mdatOff := uint32(len(draft) - len(mdatPayload.Bytes()))
	full := buildFull(mdatOff)
	if err := os.WriteFile(src, full, 0o644); err != nil {
		t.Fatal(err)
	}

	preview, err := BuildPreviewMP4(src, 1)
	if err != nil {
		t.Fatalf("BuildPreviewMP4 failed: %v", err)
	}

	// Verify preview contains ONLY the 2 keyframes (and NOT the P-frames)
	if !bytes.Contains(preview, samples[0]) || !bytes.Contains(preview, samples[3]) {
		t.Fatalf("preview missing expected keyframes")
	}
	if bytes.Contains(preview, samples[1]) || bytes.Contains(preview, samples[4]) {
		t.Fatalf("preview should not contain P-frames")
	}

	// Verify output is FastStart (moov before mdat) and stco has 2 chunks (1 per keyframe)
	prevPath := filepath.Join(tmp, "preview.mp4")
	_ = os.WriteFile(prevPath, preview, 0o644)
	if !IsFastStart(prevPath) {
		t.Fatalf("preview MP4 must be FastStart")
	}
	boxes, err := readTopLevelBoxes(bytes.NewReader(preview))
	if err != nil || len(boxes) != 3 || boxes[1].typ != "moov" || boxes[2].typ != "mdat" {
		t.Fatalf("unexpected preview boxes: %+v err=%v", boxes, err)
	}
	pt, err := parseVideoTrackForPreview(preview[boxes[1].offset+8 : boxes[1].offset+boxes[1].size])
	if err != nil {
		t.Fatalf("parse preview moov failed: %v", err)
	}
	if len(pt.chunkOffsets) != 2 || len(pt.stsz) != 2 {
		t.Fatalf("expected 2 chunks & 2 samples, got chunks=%d stsz=%d", len(pt.chunkOffsets), len(pt.stsz))
	}
	// Each keyframe spans 3 original frames = 3000 ticks -> total duration preserved at 6000 ticks!
	var totalDur uint64
	for _, e := range pt.stts {
		totalDur += uint64(e.count) * uint64(e.delta)
	}
	if totalDur != 6000 {
		t.Fatalf("expected preserved duration 6000, got %d", totalDur)
	}
	// Verify each chunk offset points to exact keyframe bytes
	if !bytes.Equal(preview[pt.chunkOffsets[0]:pt.chunkOffsets[0]+int64(pt.stsz[0])], samples[0]) {
		t.Fatalf("chunk 0 offset does not point to keyframe 1")
	}
	if !bytes.Equal(preview[pt.chunkOffsets[1]:pt.chunkOffsets[1]+int64(pt.stsz[1])], samples[3]) {
		t.Fatalf("chunk 1 offset does not point to keyframe 2")
	}
}
