package storage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
)

// BuildPreviewMP4 builds a lossless, zero-reencode FastStart MP4 containing only the
// sync keyframes (I-frames, typically ~2 fps on Tesla HW4) from srcPath.
//
// Why: Tesla HW4 6-camera raw bitrate is ~37 Mbps (113 MB per 24s), which exceeds cellular
// garage uplinks (~5-10 Mbps) by 4-7x. Extracting only I-frames reduces 6-camera bitrate
// by ~6.6x (to ~5.7 Mbps total) with zero CPU transcoding, preserves exact original clip
// duration & wall-clock sync, and writes 1 chunk per keyframe in stco for instant HTTP Range
// streaming and accurate AVPlayer buffering progress.
//
// stride=1 keeps every keyframe (~2 fps); stride=2 keeps every 2nd keyframe (~1 fps).
func BuildPreviewMP4(srcPath string, stride int) ([]byte, error) {
	if stride < 1 {
		stride = 1
	}
	f, err := os.Open(srcPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	boxes, err := readTopLevelBoxes(f)
	if err != nil {
		return nil, err
	}
	var moovBox *mp4TopBox
	for i := range boxes {
		if boxes[i].typ == "moov" {
			moovBox = &boxes[i]
			break
		}
	}
	if moovBox == nil || moovBox.size <= 8 || moovBox.size > 16<<20 {
		return nil, errors.New("moov box not found or too large")
	}

	moovBody := make([]byte, moovBox.size-moovBox.headerLen)
	if _, err := f.Seek(moovBox.offset+moovBox.headerLen, io.SeekStart); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(f, moovBody); err != nil {
		return nil, err
	}

	parsed, err := parseVideoTrackForPreview(moovBody)
	if err != nil {
		return nil, err
	}
	if len(parsed.stss) == 0 || len(parsed.stsz) == 0 {
		return nil, errors.New("missing keyframe or sample size tables")
	}

	// Compute exact byte offset of every sample in the original file using stsc + stco/co64 + stsz.
	sampleOffsets, err := computeSampleOffsets(parsed.stsc, parsed.chunkOffsets, parsed.stsz)
	if err != nil {
		return nil, err
	}

	// Expand stts into per-sample durations so each kept keyframe spans the exact wall-clock
	// time until the next kept keyframe (preserving 100% identical clip duration & sync!).
	sampleDurs := expandSTTS(parsed.stts, len(parsed.stsz))

	// Select keyframe sample indices (0-based).
	var keptIdx []int
	for i := 0; i < len(parsed.stss); i += stride {
		idx := int(parsed.stss[i]) - 1
		if idx >= 0 && idx < len(parsed.stsz) && idx < len(sampleOffsets) {
			keptIdx = append(keptIdx, idx)
		}
	}
	if len(keptIdx) == 0 {
		return nil, errors.New("no valid keyframes selected")
	}

	// Calculate per-keyframe duration so total track duration matches original exactly.
	kfSizes := make([]uint32, len(keptIdx))
	kfDurs := make([]uint32, len(keptIdx))
	var mdatTotal int64
	for k, sIdx := range keptIdx {
		kfSizes[k] = parsed.stsz[sIdx]
		mdatTotal += int64(kfSizes[k])
		nextIdx := len(parsed.stsz)
		if k+1 < len(keptIdx) {
			nextIdx = keptIdx[k+1]
		}
		var d uint64
		for j := sIdx; j < nextIdx && j < len(sampleDurs); j++ {
			d += uint64(sampleDurs[j])
		}
		if d == 0 {
			d = 1
		}
		kfDurs[k] = uint32(d)
	}

	// Build ftyp box (24 bytes).
	ftyp := makeMP4Box("ftyp", []byte("mp42\x00\x00\x00\x00mp42isom"))

	// Build moov twice: first with placeholder stco offsets to know exact moov size,
	// then with exact final stco offsets pointing directly into mdat (1 chunk per keyframe!).
	placeholderOffsets := make([]uint32, len(keptIdx))
	moovDraft := buildPreviewMoov(parsed, kfSizes, kfDurs, placeholderOffsets)

	mdatHeaderOffset := int64(len(ftyp) + len(moovDraft))
	mdatDataStart := mdatHeaderOffset + 8
	if mdatDataStart+mdatTotal > 0xffffffff {
		return nil, errors.New("preview mp4 exceeds 4GB")
	}

	finalOffsets := make([]uint32, len(keptIdx))
	curOff := uint32(mdatDataStart)
	for k, sz := range kfSizes {
		finalOffsets[k] = curOff
		curOff += sz
	}
	moovFinal := buildPreviewMoov(parsed, kfSizes, kfDurs, finalOffsets)
	if len(moovFinal) != len(moovDraft) {
		return nil, errors.New("internal moov size mismatch")
	}

	// Assemble [ftyp][moov][mdat] in one pre-allocated buffer by seeking directly to keyframes.
	out := bytes.NewBuffer(make([]byte, 0, int(mdatDataStart+mdatTotal)))
	out.Write(ftyp)
	out.Write(moovFinal)

	var mdatHdr [8]byte
	binary.BigEndian.PutUint32(mdatHdr[0:4], uint32(8+mdatTotal))
	copy(mdatHdr[4:8], "mdat")
	out.Write(mdatHdr[:])

	var frameBuf []byte
	for _, sIdx := range keptIdx {
		sz := int(parsed.stsz[sIdx])
		if cap(frameBuf) < sz {
			frameBuf = make([]byte, sz)
		}
		chunk := frameBuf[:sz]
		if _, err := f.Seek(sampleOffsets[sIdx], io.SeekStart); err != nil {
			return nil, err
		}
		if _, err := io.ReadFull(f, chunk); err != nil {
			return nil, err
		}
		out.Write(chunk)
	}

	return out.Bytes(), nil
}

type sttsEntry struct {
	count uint32
	delta uint32
}

type stscEntry struct {
	firstChunk      uint32
	samplesPerChunk uint32
	descIdx         uint32
}

type parsedPreviewTrack struct {
	mvhdRaw      []byte
	tkhdRaw      []byte
	edtsRaw      []byte
	mdhdRaw      []byte
	hdlrRaw      []byte
	vmhdRaw      []byte
	dinfRaw      []byte
	stsdRaw      []byte
	stts         []sttsEntry
	stss         []uint32
	stsz         []uint32
	stsc         []stscEntry
	chunkOffsets []int64
}

func parseVideoTrackForPreview(moovBody []byte) (*parsedPreviewTrack, error) {
	pt := &parsedPreviewTrack{}
	foundVideo := false

	forEachBox(moovBody, func(typ string, raw, body []byte) {
		switch typ {
		case "mvhd":
			pt.mvhdRaw = append([]byte(nil), raw...)
		case "trak":
			if foundVideo {
				return
			}
			cand := &parsedPreviewTrack{mvhdRaw: pt.mvhdRaw}
			isVideo := false
			forEachBox(body, func(t2 string, r2, b2 []byte) {
				switch t2 {
				case "tkhd":
					cand.tkhdRaw = append([]byte(nil), r2...)
				case "edts":
					cand.edtsRaw = append([]byte(nil), r2...)
				case "mdia":
					forEachBox(b2, func(t3 string, r3, b3 []byte) {
						switch t3 {
						case "mdhd":
							cand.mdhdRaw = append([]byte(nil), r3...)
						case "hdlr":
							cand.hdlrRaw = append([]byte(nil), r3...)
							if len(b3) >= 12 && string(b3[8:12]) == "vide" {
								isVideo = true
							}
						case "minf":
							forEachBox(b3, func(t4 string, r4, b4 []byte) {
								switch t4 {
								case "vmhd":
									cand.vmhdRaw = append([]byte(nil), r4...)
								case "dinf":
									cand.dinfRaw = append([]byte(nil), r4...)
								case "stbl":
									parseSTBL(b4, cand)
								}
							})
						}
					})
				}
			})
			if isVideo && len(cand.stsdRaw) > 0 && len(cand.stsz) > 0 {
				*pt = *cand
				foundVideo = true
			}
		}
	})

	if !foundVideo || len(pt.mvhdRaw) == 0 || len(pt.tkhdRaw) == 0 || len(pt.mdhdRaw) == 0 {
		return nil, errors.New("video track metadata incomplete")
	}
	return pt, nil
}

func parseSTBL(stblBody []byte, pt *parsedPreviewTrack) {
	forEachBox(stblBody, func(typ string, raw, body []byte) {
		switch typ {
		case "stsd":
			pt.stsdRaw = append([]byte(nil), raw...)
		case "stts":
			if len(body) >= 8 {
				n := int(binary.BigEndian.Uint32(body[4:8]))
				off := 8
				for i := 0; i < n && off+8 <= len(body); i++ {
					pt.stts = append(pt.stts, sttsEntry{
						count: binary.BigEndian.Uint32(body[off : off+4]),
						delta: binary.BigEndian.Uint32(body[off+4 : off+8]),
					})
					off += 8
				}
			}
		case "stss":
			if len(body) >= 8 {
				n := int(binary.BigEndian.Uint32(body[4:8]))
				off := 8
				for i := 0; i < n && off+4 <= len(body); i++ {
					pt.stss = append(pt.stss, binary.BigEndian.Uint32(body[off:off+4]))
					off += 4
				}
			}
		case "stsz":
			if len(body) >= 12 {
				sampleSize := binary.BigEndian.Uint32(body[4:8])
				count := int(binary.BigEndian.Uint32(body[8:12]))
				if sampleSize > 0 {
					pt.stsz = make([]uint32, count)
					for i := 0; i < count; i++ {
						pt.stsz[i] = sampleSize
					}
				} else {
					off := 12
					pt.stsz = make([]uint32, 0, count)
					for i := 0; i < count && off+4 <= len(body); i++ {
						pt.stsz = append(pt.stsz, binary.BigEndian.Uint32(body[off:off+4]))
						off += 4
					}
				}
			}
		case "stsc":
			if len(body) >= 8 {
				n := int(binary.BigEndian.Uint32(body[4:8]))
				off := 8
				for i := 0; i < n && off+12 <= len(body); i++ {
					pt.stsc = append(pt.stsc, stscEntry{
						firstChunk:      binary.BigEndian.Uint32(body[off : off+4]),
						samplesPerChunk: binary.BigEndian.Uint32(body[off+4 : off+8]),
						descIdx:         binary.BigEndian.Uint32(body[off+8 : off+12]),
					})
					off += 12
				}
			}
		case "stco":
			if len(body) >= 8 {
				n := int(binary.BigEndian.Uint32(body[4:8]))
				off := 8
				for i := 0; i < n && off+4 <= len(body); i++ {
					pt.chunkOffsets = append(pt.chunkOffsets, int64(binary.BigEndian.Uint32(body[off:off+4])))
					off += 4
				}
			}
		case "co64":
			if len(body) >= 8 {
				n := int(binary.BigEndian.Uint32(body[4:8]))
				off := 8
				for i := 0; i < n && off+8 <= len(body); i++ {
					pt.chunkOffsets = append(pt.chunkOffsets, int64(binary.BigEndian.Uint64(body[off:off+8])))
					off += 8
				}
			}
		}
	})
}

func computeSampleOffsets(stsc []stscEntry, chunkOffsets []int64, stsz []uint32) ([]int64, error) {
	if len(chunkOffsets) == 0 || len(stsc) == 0 {
		return nil, errors.New("missing chunk offset or stsc table")
	}
	offsets := make([]int64, 0, len(stsz))
	sampleIdx := 0
	for chunkIdx := 0; chunkIdx < len(chunkOffsets) && sampleIdx < len(stsz); chunkIdx++ {
		chunkNum := uint32(chunkIdx + 1)
		// Find active stsc entry for chunkNum.
		spc := stsc[0].samplesPerChunk
		for _, e := range stsc {
			if e.firstChunk <= chunkNum {
				spc = e.samplesPerChunk
			} else {
				break
			}
		}
		cur := chunkOffsets[chunkIdx]
		for j := uint32(0); j < spc && sampleIdx < len(stsz); j++ {
			offsets = append(offsets, cur)
			cur += int64(stsz[sampleIdx])
			sampleIdx++
		}
	}
	if len(offsets) < len(stsz) {
		return nil, errors.New("sample offset table shorter than stsz")
	}
	return offsets, nil
}

func expandSTTS(entries []sttsEntry, total int) []uint32 {
	out := make([]uint32, 0, total)
	for _, e := range entries {
		for i := uint32(0); i < e.count && len(out) < total; i++ {
			out = append(out, e.delta)
		}
	}
	for len(out) < total {
		out = append(out, 1)
	}
	return out
}

func buildPreviewMoov(pt *parsedPreviewTrack, kfSizes, kfDurs, kfOffsets []uint32) []byte {
	// 1. stts: 1 entry per keyframe (or run-length compressed)
	var sttsBody bytes.Buffer
	sttsBody.Write([]byte{0, 0, 0, 0})
	_ = binary.Write(&sttsBody, binary.BigEndian, uint32(len(kfDurs)))
	for _, d := range kfDurs {
		_ = binary.Write(&sttsBody, binary.BigEndian, uint32(1))
		_ = binary.Write(&sttsBody, binary.BigEndian, d)
	}
	sttsBox := makeMP4Box("stts", sttsBody.Bytes())

	// 2. stsc: 1 sample per chunk (every keyframe is its own chunk -> accurate AVPlayer Range loading!)
	var stscBody bytes.Buffer
	stscBody.Write([]byte{0, 0, 0, 0})
	_ = binary.Write(&stscBody, binary.BigEndian, uint32(1))
	_ = binary.Write(&stscBody, binary.BigEndian, uint32(1)) // first_chunk = 1
	_ = binary.Write(&stscBody, binary.BigEndian, uint32(1)) // samples_per_chunk = 1
	_ = binary.Write(&stscBody, binary.BigEndian, uint32(1)) // sample_description_index = 1
	stscBox := makeMP4Box("stsc", stscBody.Bytes())

	// 3. stsz: exact byte sizes of kept keyframes
	var stszBody bytes.Buffer
	stszBody.Write([]byte{0, 0, 0, 0})
	_ = binary.Write(&stszBody, binary.BigEndian, uint32(0)) // variable sample sizes
	_ = binary.Write(&stszBody, binary.BigEndian, uint32(len(kfSizes)))
	for _, sz := range kfSizes {
		_ = binary.Write(&stszBody, binary.BigEndian, sz)
	}
	stszBox := makeMP4Box("stsz", stszBody.Bytes())

	// 4. stco: 1 chunk offset per keyframe
	var stcoBody bytes.Buffer
	stcoBody.Write([]byte{0, 0, 0, 0})
	_ = binary.Write(&stcoBody, binary.BigEndian, uint32(len(kfOffsets)))
	for _, off := range kfOffsets {
		_ = binary.Write(&stcoBody, binary.BigEndian, off)
	}
	stcoBox := makeMP4Box("stco", stcoBody.Bytes())

	var stbl bytes.Buffer
	stbl.Write(pt.stsdRaw)
	stbl.Write(sttsBox)
	stbl.Write(stscBox)
	stbl.Write(stszBox)
	stbl.Write(stcoBox)
	stblBox := makeMP4Box("stbl", stbl.Bytes())

	var minf bytes.Buffer
	if len(pt.vmhdRaw) > 0 {
		minf.Write(pt.vmhdRaw)
	}
	if len(pt.dinfRaw) > 0 {
		minf.Write(pt.dinfRaw)
	}
	minf.Write(stblBox)
	minfBox := makeMP4Box("minf", minf.Bytes())

	var mdia bytes.Buffer
	mdia.Write(pt.mdhdRaw)
	mdia.Write(pt.hdlrRaw)
	mdia.Write(minfBox)
	mdiaBox := makeMP4Box("mdia", mdia.Bytes())

	var trak bytes.Buffer
	trak.Write(pt.tkhdRaw)
	if len(pt.edtsRaw) > 0 {
		trak.Write(pt.edtsRaw)
	}
	trak.Write(mdiaBox)
	trakBox := makeMP4Box("trak", trak.Bytes())

	var moov bytes.Buffer
	moov.Write(pt.mvhdRaw)
	moov.Write(trakBox)
	return makeMP4Box("moov", moov.Bytes())
}

func makeMP4Box(typ string, body []byte) []byte {
	out := make([]byte, 8+len(body))
	binary.BigEndian.PutUint32(out[0:4], uint32(8+len(body)))
	copy(out[4:8], typ)
	copy(out[8:], body)
	return out
}

func forEachBox(buf []byte, fn func(typ string, raw, body []byte)) {
	pos := 0
	for pos+8 <= len(buf) {
		sz := int(binary.BigEndian.Uint32(buf[pos : pos+4]))
		typ := string(buf[pos+4 : pos+8])
		hdrLen := 8
		if sz == 1 && pos+16 <= len(buf) {
			sz64 := binary.BigEndian.Uint64(buf[pos+8 : pos+16])
			if sz64 > uint64(len(buf)-pos) {
				break
			}
			sz = int(sz64)
			hdrLen = 16
		} else if sz == 0 {
			sz = len(buf) - pos
		}
		if sz < hdrLen || pos+sz > len(buf) {
			break
		}
		fn(typ, buf[pos:pos+sz], buf[pos+hdrLen:pos+sz])
		pos += sz
	}
}
