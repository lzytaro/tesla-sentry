package storage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
)

// ChunkedMP4Header holds the precomputed FastStart + 1-GOP-per-chunk MP4 prefix
// ([ftyp][rewritten moov]) and the original mdat byte range on disk.
// Combining Header with the untouched mdat payload on disk yields a valid, zero-copy
// virtual MP4 stream where every keyframe GOP is its own chunk in stsc/stco so
// AVPlayer HTTP Range prefetching and seeking are fast and accurate.
type ChunkedMP4Header struct {
	Prefix      []byte
	MdatOffset  int64
	MdatSize    int64
	TotalSize   int64
	ChunkCount  int
}

// BuildChunkedMP4Header inspects srcPath and returns a lightweight (~60-250 KB)
// FastStart + 1-GOP-per-chunk header plan without copying mdat.
// Returns (nil, nil) if the file is already FastStart AND already chunked per-GOP.
func BuildChunkedMP4Header(srcPath string) (*ChunkedMP4Header, error) {
	f, err := os.Open(srcPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	boxes, err := readTopLevelBoxes(f)
	if err != nil || len(boxes) < 2 {
		return nil, errors.New("not a valid mp4")
	}

	var ftypBox, moovBox *mp4TopBox
	moovIdx := -1
	firstMdatIdx, lastMdatIdx := -1, -1
	for i := range boxes {
		b := &boxes[i]
		if b.typ == "ftyp" && ftypBox == nil && b.offset == 0 {
			ftypBox = b
			continue
		}
		if b.typ == "moov" && moovBox == nil {
			moovBox = b
			moovIdx = i
			continue
		}
		if b.typ == "mdat" {
			if firstMdatIdx == -1 {
				firstMdatIdx = i
			}
			lastMdatIdx = i
		}
	}
	if ftypBox == nil || moovBox == nil || firstMdatIdx == -1 {
		return nil, errors.New("missing ftyp/moov/mdat box")
	}
	if moovIdx > firstMdatIdx && moovIdx < lastMdatIdx {
		return nil, errors.New("moov located between mdat boxes")
	}
	if ftypBox.size <= 8 || ftypBox.size > 4096 || moovBox.size <= 8 || moovBox.size > 16<<20 {
		return nil, errors.New("unexpected ftyp/moov size")
	}

	// Verify the media payload span [firstMdat .. lastMdat] forms one contiguous byte range on disk.
	// Any leading/trailing free/skip boxes outside [firstMdat .. lastMdat] (such as [ftyp][free][moov][mdat]
	// produced by CopyMP4FastStart) are cleanly excluded from the zero-copy payload window.
	payloadStart := boxes[firstMdatIdx].offset
	payloadEnd := boxes[firstMdatIdx].offset + boxes[firstMdatIdx].size
	for i := firstMdatIdx + 1; i <= lastMdatIdx; i++ {
		if boxes[i].offset != payloadEnd {
			return nil, errors.New("non-contiguous boxes inside mdat span")
		}
		payloadEnd += boxes[i].size
	}
	payloadSize := payloadEnd - payloadStart

	ftypBytes := make([]byte, ftypBox.size)
	if _, err := f.Seek(ftypBox.offset, io.SeekStart); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(f, ftypBytes); err != nil {
		return nil, err
	}

	moovBody := make([]byte, moovBox.size-moovBox.headerLen)
	if _, err := f.Seek(moovBox.offset+moovBox.headerLen, io.SeekStart); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(f, moovBody); err != nil {
		return nil, err
	}

	pt, err := parseVideoTrackForPreview(moovBody)
	if err != nil || len(pt.stss) == 0 || len(pt.stsz) == 0 {
		return nil, errors.New("video track metadata incomplete")
	}

	sampleOffsets, err := computeSampleOffsets(pt.stsc, pt.chunkOffsets, pt.stsz)
	if err != nil {
		return nil, err
	}

	alreadyFastStart := moovBox.offset < payloadStart
	if alreadyFastStart && len(pt.chunkOffsets) >= len(pt.stss) {
		chunkStartSet := make(map[int64]struct{}, len(pt.chunkOffsets))
		for _, co := range pt.chunkOffsets {
			chunkStartSet[co] = struct{}{}
		}
		allKFAligned := true
		for _, sNum := range pt.stss {
			idx := int(sNum) - 1
			if idx >= 0 && idx < len(sampleOffsets) {
				if _, ok := chunkStartSet[sampleOffsets[idx]]; !ok {
					allKFAligned = false
					break
				}
			}
		}
		if allKFAligned {
			return nil, nil
		}
	}

	// Mark every keyframe in stss as a mandatory GOP chunk boundary, AND also split a new
	// chunk whenever two adjacent samples are non-contiguous on disk (e.g. across multi-mdat headers).
	isKeyframe := make(map[int]bool, len(pt.stss))
	for _, sNum := range pt.stss {
		idx := int(sNum) - 1
		if idx >= 0 && idx < len(pt.stsz) {
			isKeyframe[idx] = true
		}
	}

	var chunkOrigOffsets []int64
	var chunkSampleCounts []uint32
	for s := 0; s < len(pt.stsz); s++ {
		off := sampleOffsets[s]
		sz := int64(pt.stsz[s])
		if off < payloadStart+8 || off+sz > payloadEnd {
			return nil, errors.New("sample offset outside payload bounds")
		}
		needNewChunk := s == 0 || isKeyframe[s] || off != sampleOffsets[s-1]+int64(pt.stsz[s-1])
		if needNewChunk {
			chunkOrigOffsets = append(chunkOrigOffsets, off)
			chunkSampleCounts = append(chunkSampleCounts, 1)
		} else {
			chunkSampleCounts[len(chunkSampleCounts)-1]++
		}
	}
	if len(chunkOrigOffsets) == 0 {
		return nil, errors.New("no valid chunks constructed")
	}

	// Decide 32-bit stco vs 64-bit co64 deterministically across both passes.
	use64 := (int64(len(ftypBytes)) + moovBox.size + int64(len(chunkOrigOffsets)*16) + payloadSize) > 0xffffffff

	// Pass 1: build draft moov with delta=0 to measure exact final moov length.
	draftMoov, err := rewriteMoovGOPChunks(moovBody, chunkOrigOffsets, chunkSampleCounts, payloadStart, payloadEnd, 0, use64)
	if err != nil {
		return nil, err
	}

	newPayloadOffset := int64(len(ftypBytes)) + int64(len(draftMoov))
	payloadDelta := newPayloadOffset - payloadStart

	// Pass 2: build final moov with exact shifted chunk offsets.
	finalMoov, err := rewriteMoovGOPChunks(moovBody, chunkOrigOffsets, chunkSampleCounts, payloadStart, payloadEnd, payloadDelta, use64)
	if err != nil {
		return nil, err
	}
	if len(finalMoov) != len(draftMoov) {
		return nil, errors.New("moov rewrite size mismatch")
	}

	prefix := make([]byte, 0, len(ftypBytes)+len(finalMoov))
	prefix = append(prefix, ftypBytes...)
	prefix = append(prefix, finalMoov...)

	return &ChunkedMP4Header{
		Prefix:     prefix,
		MdatOffset: payloadStart,
		MdatSize:   payloadSize,
		TotalSize:  int64(len(prefix)) + payloadSize,
		ChunkCount: len(chunkOrigOffsets),
	}, nil
}

// NewVirtualReadSeeker wraps an already-open ReadSeeker for the source MP4 file
// into a zero-copy virtual ReadSeeker serving [Prefix][original mdat].
func (h *ChunkedMP4Header) NewVirtualReadSeeker(src io.ReadSeeker) io.ReadSeeker {
	return &chunkedMP4ReadSeeker{
		hdr: h,
		src: src,
	}
}

type chunkedMP4ReadSeeker struct {
	hdr *ChunkedMP4Header
	src io.ReadSeeker
	pos int64
}

func (r *chunkedMP4ReadSeeker) Read(p []byte) (int, error) {
	if r.pos >= r.hdr.TotalSize {
		return 0, io.EOF
	}
	prefixLen := int64(len(r.hdr.Prefix))
	if r.pos < prefixLen {
		n := copy(p, r.hdr.Prefix[r.pos:])
		r.pos += int64(n)
		return n, nil
	}
	rem := r.hdr.TotalSize - r.pos
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	diskOff := r.hdr.MdatOffset + (r.pos - prefixLen)
	if _, err := r.src.Seek(diskOff, io.SeekStart); err != nil {
		return 0, err
	}
	n, err := r.src.Read(p)
	r.pos += int64(n)
	return n, err
}

func (r *chunkedMP4ReadSeeker) Seek(offset int64, whence int) (int64, error) {
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = r.pos + offset
	case io.SeekEnd:
		next = r.hdr.TotalSize + offset
	default:
		return 0, errors.New("invalid whence")
	}
	if next < 0 {
		return 0, errors.New("negative seek offset")
	}
	r.pos = next
	return r.pos, nil
}

// rewriteMoovGOPChunks preserves every atom in moov verbatim while replacing stsc and
// stco/co64 inside the first video track with 1-GOP-per-chunk tables, and shifting
// any other tracks' stco/co64 offsets inside [mdatStart, mdatEnd) by mdatDelta.
func rewriteMoovGOPChunks(moovBody []byte, chunkOrigOffsets []int64, chunkSampleCounts []uint32, mdatStart, mdatEnd, mdatDelta int64, use64 bool) ([]byte, error) {
	var out bytes.Buffer
	rewroteVideo := false
	var firstErr error

	forEachBox(moovBody, func(typ string, raw, body []byte) {
		if firstErr != nil {
			return
		}
		if typ != "trak" {
			out.Write(raw)
			return
		}
		if !rewroteVideo && isVideoTrak(body) {
			newTrak, err := rewriteVideoTrak(body, chunkOrigOffsets, chunkSampleCounts, mdatDelta, use64)
			if err != nil {
				firstErr = err
				return
			}
			out.Write(newTrak)
			rewroteVideo = true
			return
		}
		// Non-video track: copy verbatim and shift stco/co64 offsets pointing into mdat.
		cloned := append([]byte(nil), raw...)
		hdrLen := boxHeaderLen(raw)
		if err := shiftChunkOffsetsInRange(cloned[hdrLen:], mdatStart, mdatEnd, mdatDelta); err != nil {
			firstErr = err
			return
		}
		out.Write(cloned)
	})

	if firstErr != nil {
		return nil, firstErr
	}
	if !rewroteVideo {
		return nil, errors.New("video track not found during moov rewrite")
	}
	return makeMP4Box("moov", out.Bytes()), nil
}

func boxHeaderLen(raw []byte) int {
	if len(raw) >= 16 && binary.BigEndian.Uint32(raw[0:4]) == 1 {
		return 16
	}
	return 8
}

func isVideoTrak(trakBody []byte) bool {
	found := false
	forEachBox(trakBody, func(typ string, _, body []byte) {
		if typ != "mdia" {
			return
		}
		forEachBox(body, func(t2 string, _, b2 []byte) {
			if t2 == "hdlr" && len(b2) >= 12 && string(b2[8:12]) == "vide" {
				found = true
			}
		})
	})
	return found
}

func rewriteVideoTrak(trakBody []byte, chunkOrigOffsets []int64, chunkSampleCounts []uint32, mdatDelta int64, use64 bool) ([]byte, error) {
	var out bytes.Buffer
	var firstErr error
	forEachBox(trakBody, func(typ string, raw, body []byte) {
		if firstErr != nil {
			return
		}
		if typ == "mdia" {
			nb, err := rewriteVideoMdia(body, chunkOrigOffsets, chunkSampleCounts, mdatDelta, use64)
			if err != nil {
				firstErr = err
				return
			}
			out.Write(nb)
		} else {
			out.Write(raw)
		}
	})
	if firstErr != nil {
		return nil, firstErr
	}
	return makeMP4Box("trak", out.Bytes()), nil
}

func rewriteVideoMdia(mdiaBody []byte, chunkOrigOffsets []int64, chunkSampleCounts []uint32, mdatDelta int64, use64 bool) ([]byte, error) {
	var out bytes.Buffer
	var firstErr error
	forEachBox(mdiaBody, func(typ string, raw, body []byte) {
		if firstErr != nil {
			return
		}
		if typ == "minf" {
			nb, err := rewriteVideoMinf(body, chunkOrigOffsets, chunkSampleCounts, mdatDelta, use64)
			if err != nil {
				firstErr = err
				return
			}
			out.Write(nb)
		} else {
			out.Write(raw)
		}
	})
	if firstErr != nil {
		return nil, firstErr
	}
	return makeMP4Box("mdia", out.Bytes()), nil
}

func rewriteVideoMinf(minfBody []byte, chunkOrigOffsets []int64, chunkSampleCounts []uint32, mdatDelta int64, use64 bool) ([]byte, error) {
	var out bytes.Buffer
	var firstErr error
	forEachBox(minfBody, func(typ string, raw, body []byte) {
		if firstErr != nil {
			return
		}
		if typ == "stbl" {
			nb, err := rewriteVideoSTBL(body, chunkOrigOffsets, chunkSampleCounts, mdatDelta, use64)
			if err != nil {
				firstErr = err
				return
			}
			out.Write(nb)
		} else {
			out.Write(raw)
		}
	})
	if firstErr != nil {
		return nil, firstErr
	}
	return makeMP4Box("minf", out.Bytes()), nil
}

func rewriteVideoSTBL(stblBody []byte, chunkOrigOffsets []int64, chunkSampleCounts []uint32, mdatDelta int64, use64 bool) ([]byte, error) {
	// Run-length compress stsc entries: emit a new entry only when samplesPerChunk changes.
	type rleEntry struct {
		firstChunk uint32
		spc        uint32
	}
	entries := make([]rleEntry, 0, len(chunkSampleCounts))
	for i, spc := range chunkSampleCounts {
		if len(entries) == 0 || entries[len(entries)-1].spc != spc {
			entries = append(entries, rleEntry{
				firstChunk: uint32(i + 1),
				spc:        spc,
			})
		}
	}

	var stscBuf bytes.Buffer
	stscBuf.Write([]byte{0, 0, 0, 0})
	_ = binary.Write(&stscBuf, binary.BigEndian, uint32(len(entries)))
	for _, e := range entries {
		_ = binary.Write(&stscBuf, binary.BigEndian, e.firstChunk)
		_ = binary.Write(&stscBuf, binary.BigEndian, e.spc)
		_ = binary.Write(&stscBuf, binary.BigEndian, uint32(1))
	}
	stscBox := makeMP4Box("stsc", stscBuf.Bytes())

	var offsetBox []byte
	if use64 {
		var coBuf bytes.Buffer
		coBuf.Write([]byte{0, 0, 0, 0})
		_ = binary.Write(&coBuf, binary.BigEndian, uint32(len(chunkOrigOffsets)))
		for _, orig := range chunkOrigOffsets {
			shifted := orig + mdatDelta
			if shifted < 0 {
				return nil, errors.New("negative shifted co64 offset")
			}
			_ = binary.Write(&coBuf, binary.BigEndian, uint64(shifted))
		}
		offsetBox = makeMP4Box("co64", coBuf.Bytes())
	} else {
		var stcoBuf bytes.Buffer
		stcoBuf.Write([]byte{0, 0, 0, 0})
		_ = binary.Write(&stcoBuf, binary.BigEndian, uint32(len(chunkOrigOffsets)))
		for _, orig := range chunkOrigOffsets {
			shifted := orig + mdatDelta
			if shifted < 0 || shifted > 0xffffffff {
				return nil, errors.New("stco offset out of 32-bit range")
			}
			_ = binary.Write(&stcoBuf, binary.BigEndian, uint32(shifted))
		}
		offsetBox = makeMP4Box("stco", stcoBuf.Bytes())
	}

	var out bytes.Buffer
	wroteSTSC := false
	wroteOffset := false
	forEachBox(stblBody, func(typ string, raw, _ []byte) {
		switch typ {
		case "stsc":
			if !wroteSTSC {
				out.Write(stscBox)
				wroteSTSC = true
			}
		case "stco", "co64":
			if !wroteOffset {
				out.Write(offsetBox)
				wroteOffset = true
			}
		default:
			out.Write(raw)
		}
	})
	if !wroteSTSC {
		out.Write(stscBox)
	}
	if !wroteOffset {
		out.Write(offsetBox)
	}
	return makeMP4Box("stbl", out.Bytes()), nil
}

func shiftChunkOffsetsInRange(buf []byte, rangeStart, rangeEnd, delta int64) error {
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
		body := buf[pos+hdrLen : pos+sz]
		switch typ {
		case "trak", "mdia", "minf", "stbl", "edts", "dinf", "udta":
			if err := shiftChunkOffsetsInRange(body, rangeStart, rangeEnd, delta); err != nil {
				return err
			}
		case "stco":
			if len(body) >= 8 {
				count := int(binary.BigEndian.Uint32(body[4:8]))
				off := 8
				for i := 0; i < count && off+4 <= len(body); i++ {
					val := int64(binary.BigEndian.Uint32(body[off : off+4]))
					if val < rangeStart || val >= rangeEnd {
						return errors.New("non-video chunk offset outside mdat")
					}
					shifted := val + delta
					if shifted < 0 || shifted > 0xffffffff {
						return errors.New("non-video stco overflow")
					}
					binary.BigEndian.PutUint32(body[off:off+4], uint32(shifted))
					off += 4
				}
			}
		case "co64":
			if len(body) >= 8 {
				count := int(binary.BigEndian.Uint32(body[4:8]))
				off := 8
				for i := 0; i < count && off+8 <= len(body); i++ {
					val := int64(binary.BigEndian.Uint64(body[off : off+8]))
					if val < rangeStart || val >= rangeEnd {
						return errors.New("non-video co64 offset outside mdat")
					}
					shifted := val + delta
					if shifted < 0 {
						return errors.New("non-video co64 underflow")
					}
					binary.BigEndian.PutUint64(body[off:off+8], uint64(shifted))
					off += 8
				}
			}
		}
		pos += sz
	}
	return nil
}
