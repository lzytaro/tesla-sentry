package storage

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
)

type mp4TopBox struct {
	typ       string
	offset    int64
	size      int64
	headerLen int64
}

// IsFastStart returns true if the MP4 file already places its "moov" box before "mdat"
// (or is not a standard MP4 requiring relocation). Reads only top-level box headers.
func IsFastStart(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return true
	}
	defer f.Close()

	boxes, err := readTopLevelBoxes(f)
	if err != nil || len(boxes) == 0 {
		return true
	}
	seenMdat := false
	for _, b := range boxes {
		if b.typ == "mdat" {
			seenMdat = true
		} else if b.typ == "moov" {
			return !seenMdat
		}
	}
	return true
}

// CopyMP4FastStart copies src to dstPath atomically while relocating a trailing "moov" atom
// ahead of "mdat" (lossless MP4 FastStart). Preserves total file size identically so size-based
// cache checks remain exact, and preserves all video frames & Tesla SEI protobuf NALs bit-for-bit.
// If the file is already FastStart or not a movable MP4, falls back cleanly to a plain streaming copy.
func CopyMP4FastStart(srcPath, dstTmpPath string) error {
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()

	boxes, err := readTopLevelBoxes(in)
	if err != nil || !needsFastStart(boxes) {
		if _, err := in.Seek(0, io.SeekStart); err != nil {
			return err
		}
		return copyPlain(in, dstTmpPath)
	}

	var moovBox mp4TopBox
	for _, b := range boxes {
		if b.typ == "moov" {
			moovBox = b
			break
		}
	}
	// Safety cap: Tesla moov atoms are ~60KB-300KB; skip relocation if unexpectedly huge (>16MB).
	if moovBox.size <= 8 || moovBox.size > 16<<20 {
		if _, err := in.Seek(0, io.SeekStart); err != nil {
			return err
		}
		return copyPlain(in, dstTmpPath)
	}

	moovBytes := make([]byte, moovBox.size)
	if _, err := in.Seek(moovBox.offset, io.SeekStart); err != nil {
		return err
	}
	if _, err := io.ReadFull(in, moovBytes); err != nil {
		return err
	}

	// Calculate insertion point (right after leading ftyp/free boxes, immediately before mdat)
	// and shift every chunk offset in stco/co64 that lies between insertAt and moovBox.offset.
	var insertAt int64
	var beforeMoov []mp4TopBox
	var afterMoov []mp4TopBox
	seenMdat := false
	for _, b := range boxes {
		if b.typ == "moov" {
			continue
		}
		if !seenMdat && b.typ != "mdat" {
			beforeMoov = append(beforeMoov, b)
			insertAt += b.size
		} else {
			seenMdat = true
			afterMoov = append(afterMoov, b)
		}
	}

	if err := shiftChunkOffsets(moovBytes[moovBox.headerLen:], insertAt, moovBox.offset, moovBox.size); err != nil {
		// Fall back safely to plain copy if 32-bit stco would overflow (>4GB clip).
		if _, sErr := in.Seek(0, io.SeekStart); sErr != nil {
			return sErr
		}
		return copyPlain(in, dstTmpPath)
	}

	out, err := os.OpenFile(dstTmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}

	copyBox := func(b mp4TopBox) error {
		if _, err := in.Seek(b.offset, io.SeekStart); err != nil {
			return err
		}
		buf := make([]byte, 256*1024)
		_, err := io.CopyBuffer(out, io.LimitReader(in, b.size), buf)
		return err
	}

	for _, b := range beforeMoov {
		if err := copyBox(b); err != nil {
			_ = out.Close()
			return err
		}
	}
	if _, err := out.Write(moovBytes); err != nil {
		_ = out.Close()
		return err
	}
	for _, b := range afterMoov {
		if err := copyBox(b); err != nil {
			_ = out.Close()
			return err
		}
	}
	return out.Close()
}

func copyPlain(in io.Reader, dstTmpPath string) error {
	out, err := os.OpenFile(dstTmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	buf := make([]byte, 256*1024)
	_, copyErr := io.CopyBuffer(out, in, buf)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func readTopLevelBoxes(rs io.ReadSeeker) ([]mp4TopBox, error) {
	fileSize, err := rs.Seek(0, io.SeekEnd)
	if err != nil || fileSize < 16 {
		return nil, err
	}
	var boxes []mp4TopBox
	var pos int64
	var hdr [16]byte
	for pos+8 <= fileSize {
		if _, err := rs.Seek(pos, io.SeekStart); err != nil {
			return nil, err
		}
		if _, err := io.ReadFull(rs, hdr[:8]); err != nil {
			return nil, err
		}
		size := int64(binary.BigEndian.Uint32(hdr[0:4]))
		typ := string(hdr[4:8])
		hdrLen := int64(8)
		if size == 1 {
			if _, err := io.ReadFull(rs, hdr[8:16]); err != nil {
				return nil, err
			}
			size = int64(binary.BigEndian.Uint64(hdr[8:16]))
			hdrLen = 16
		} else if size == 0 {
			size = fileSize - pos
		}
		if size < hdrLen || pos+size > fileSize {
			return nil, errors.New("invalid mp4 box size")
		}
		boxes = append(boxes, mp4TopBox{
			typ:       typ,
			offset:    pos,
			size:      size,
			headerLen: hdrLen,
		})
		pos += size
	}
	if pos != fileSize {
		return nil, errors.New("truncated mp4 top-level boxes")
	}
	return boxes, nil
}

func needsFastStart(boxes []mp4TopBox) bool {
	if len(boxes) < 2 || boxes[0].typ != "ftyp" {
		return false
	}
	mdatIdx, moovIdx := -1, -1
	for i, b := range boxes {
		if b.typ == "mdat" && mdatIdx == -1 {
			mdatIdx = i
		} else if b.typ == "moov" && moovIdx == -1 {
			moovIdx = i
		}
	}
	return mdatIdx >= 0 && moovIdx > mdatIdx
}

// shiftChunkOffsets recursively walks container atoms inside moov and shifts every stco/co64
// chunk offset located in [insertAt, oldMoovOffset) forward by delta (moov size).
func shiftChunkOffsets(buf []byte, insertAt, oldMoovOffset, delta int64) error {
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
			if err := shiftChunkOffsets(body, insertAt, oldMoovOffset, delta); err != nil {
				return err
			}
		case "stco":
			if len(body) >= 8 {
				count := int(binary.BigEndian.Uint32(body[4:8]))
				off := 8
				for i := 0; i < count && off+4 <= len(body); i++ {
					val := int64(binary.BigEndian.Uint32(body[off : off+4]))
					if val >= insertAt && val < oldMoovOffset {
						shifted := val + delta
						if shifted > 0xffffffff {
							return errors.New("stco 32-bit offset overflow")
						}
						binary.BigEndian.PutUint32(body[off:off+4], uint32(shifted))
					}
					off += 4
				}
			}
		case "co64":
			if len(body) >= 8 {
				count := int(binary.BigEndian.Uint32(body[4:8]))
				off := 8
				for i := 0; i < count && off+8 <= len(body); i++ {
					val := int64(binary.BigEndian.Uint64(body[off : off+8]))
					if val >= insertAt && val < oldMoovOffset {
						binary.BigEndian.PutUint64(body[off:off+8], uint64(val+delta))
					}
					off += 8
				}
			}
		}
		pos += sz
	}
	return nil
}
