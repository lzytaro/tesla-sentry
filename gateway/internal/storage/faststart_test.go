package storage

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func buildBox(typ string, payload []byte) []byte {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.BigEndian, uint32(8+len(payload)))
	b.WriteString(typ)
	b.Write(payload)
	return b.Bytes()
}

func TestCopyMP4FastStartRelocatesMoovAndShiftsStco(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "tesla-raw.mp4")
	dst := filepath.Join(tmp, "tesla-faststart.mp4")

	ftyp := buildBox("ftyp", []byte("mp42\x00\x00\x00\x00mp42isom"))
	free := buildBox("free", nil)
	mdatPayload := []byte("HELLO_TESLA_VIDEO_AND_SEI_DATA_1234567890")
	mdat := buildBox("mdat", mdatPayload)

	origMdatDataOffset := uint32(len(ftyp) + len(free) + 8)
	var stcoBody bytes.Buffer
	stcoBody.Write([]byte{0, 0, 0, 0}) // version + flags
	_ = binary.Write(&stcoBody, binary.BigEndian, uint32(1))
	_ = binary.Write(&stcoBody, binary.BigEndian, origMdatDataOffset)

	stco := buildBox("stco", stcoBody.Bytes())
	stbl := buildBox("stbl", stco)
	minf := buildBox("minf", stbl)
	mdia := buildBox("mdia", minf)
	trak := buildBox("trak", mdia)
	moov := buildBox("moov", trak)

	var raw bytes.Buffer
	raw.Write(ftyp)
	raw.Write(free)
	raw.Write(mdat)
	raw.Write(moov)
	if err := os.WriteFile(src, raw.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	if IsFastStart(src) {
		t.Fatalf("expected raw trailing-moov file to report IsFastStart=false")
	}

	if err := CopyMP4FastStart(src, dst); err != nil {
		t.Fatalf("CopyMP4FastStart failed: %v", err)
	}

	if !IsFastStart(dst) {
		t.Fatalf("expected output file to report IsFastStart=true")
	}

	outBytes, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if len(outBytes) != raw.Len() {
		t.Fatalf("expected identical file size (%d), got %d", raw.Len(), len(outBytes))
	}

	// Verify shifted stco offset points to the exact mdatPayload bytes in the rewritten file!
	stcoIdx := bytes.Index(outBytes, []byte("stco"))
	if stcoIdx < 0 {
		t.Fatalf("stco atom not found in output")
	}
	newOffset := binary.BigEndian.Uint32(outBytes[stcoIdx+12 : stcoIdx+16])
	wantOffset := origMdatDataOffset + uint32(len(moov))
	if newOffset != wantOffset {
		t.Fatalf("expected shifted stco offset %d, got %d", wantOffset, newOffset)
	}
	gotData := outBytes[newOffset : newOffset+uint32(len(mdatPayload))]
	if !bytes.Equal(gotData, mdatPayload) {
		t.Fatalf("mdat payload at shifted offset mismatch: got %q, want %q", gotData, mdatPayload)
	}
}
