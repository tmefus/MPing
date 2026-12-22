package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func writeTemp(t *testing.T, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func le32(v uint32) []byte {
	b := make([]byte, 4)
	binary.LittleEndian.PutUint32(b, v)
	return b
}

func flacBlock(blockType byte, last bool, body []byte) []byte {
	h := []byte{blockType, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}
	if last {
		h[0] |= 0x80
	}
	return append(h, body...)
}

func flacStreamInfo(rate uint32, channels int, totalSamples uint64) []byte {
	b := make([]byte, 34)
	b[0], b[1] = 0x10, 0x00
	b[2], b[3] = 0x10, 0x00
	v := uint64(rate&0xFFFFF)<<44 | uint64((channels-1)&7)<<41 | uint64(15)<<36 | (totalSamples & (1<<36 - 1))
	binary.BigEndian.PutUint64(b[10:18], v)
	return b
}

func vorbisComment(vendor string, kv [][2]string) []byte {
	var b bytes.Buffer
	b.Write(le32(uint32(len(vendor))))
	b.WriteString(vendor)
	b.Write(le32(uint32(len(kv))))
	for _, e := range kv {
		s := e[0] + "=" + e[1]
		b.Write(le32(uint32(len(s))))
		b.WriteString(s)
	}
	return b.Bytes()
}

func flacPicture(mime string, data []byte) []byte {
	var b bytes.Buffer
	be := func(v uint32) {
		var t [4]byte
		binary.BigEndian.PutUint32(t[:], v)
		b.Write(t[:])
	}
	be(3) // front cover
	be(uint32(len(mime)))
	b.WriteString(mime)
	be(0)  // description
	be(1)  // width
	be(1)  // height
	be(24) // depth
	be(0)  // colors
	be(uint32(len(data)))
	b.Write(data)
	return b.Bytes()
}

var jpegStub = []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01}

func TestReadFLACTagsDurationAndEmbeddedCover(t *testing.T) {
	path := writeTemp(t, "song.flac", nil)
	var data []byte
	data = append(data, "fLaC"...)
	data = append(data, flacBlock(0, false, flacStreamInfo(44100, 2, 44100*3+22050))...)
	data = append(data, flacBlock(4, false, make([]byte, 16))...) // padding
	data = append(data, flacBlock(6, false, flacPicture("image/jpeg", jpegStub))...)
	data = append(data, flacBlock(2, true, vorbisComment("test", [][2]string{
		{"TITLE", "夜航"}, {"ARTIST", "林雾"}, {"ALBUM", "慢车"},
	}))...)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	tags, pic := readMeta(path)
	if tags.title != "夜航" || tags.artist != "林雾" || tags.album != "慢车" {
		t.Fatalf("flac tags = %+v", tags)
	}
	if tags.durationMS != 3500 {
		t.Fatalf("flac duration = %d ms, want 3500", tags.durationMS)
	}
	if pic == nil || pic.mime != "image/jpeg" || !bytes.Equal(pic.data, jpegStub) {
		t.Fatalf("flac cover = %+v", pic)
	}
}
func TestTextFrameDecodesISO8859(t *testing.T) {
	if got := textFrame([]byte{0x00, 'C', 'a', 'f', 0xE9, 0x00}); got != "Café" {
		t.Fatalf("latin1 textFrame = %q, want Café", got)
	}
	if got := textFrame(append([]byte{0x03}, append([]byte("é x"), 0)...)); got != "é x" {
		t.Fatalf("utf8 textFrame = %q", got)
	}
}

func TestScanFlacKeepsTagsDurationAndEmbeddedCover(t *testing.T) {
	dir := t.TempDir()
	lib := filepath.Join(dir, "music")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	var data []byte
	data = append(data, "fLaC"...)
	data = append(data, flacBlock(0, false, flacStreamInfo(48000, 2, 48000*4))...)
	data = append(data, flacBlock(6, false, flacPicture("image/png", append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 16)...)))...)
	data = append(data, flacBlock(2, true, vorbisComment("t", [][2]string{{"TITLE", "Slow Morning"}, {"ARTIST", "River Lights"}}))...)
	if err := os.WriteFile(filepath.Join(lib, "01 - slow.flac"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := Open(filepath.Join(dir, "data", "mping.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sc := newScanner(lib, st, newLogger())
	if err := sc.Scan(); err != nil {
		t.Fatal(err)
	}
	cands, err := st.ActiveCandidates()
	if err != nil || len(cands) != 1 {
		t.Fatalf("candidates = %v, err = %v", cands, err)
	}
	tr, err := st.GetTrack(cands[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if tr.Title != "Slow Morning" || tr.Artist != "River Lights" {
		t.Fatalf("scanned tags = %q / %q", tr.Title, tr.Artist)
	}
	if tr.DurationMS != 4000 {
		t.Fatalf("scanned duration = %d ms, want 4000", tr.DurationMS)
	}
	if tr.CoverHash == "" || tr.CoverMIME != "image/png" {
		t.Fatalf("scanned cover hash=%q mime=%q, want embedded png", tr.CoverHash, tr.CoverMIME)
	}
}

// The demo generator must declare UTF-8 in its ID3v2.3 frames; writing UTF-8
// bytes with the ISO-8859-1 flag turns Chinese titles into mojibake.
func TestDemoFilesDeclareUTF8Tags(t *testing.T) {
	dir := t.TempDir()
	if _, err := Generate(dir, 1); err != nil {
		t.Fatal(err)
	}
	paths, err := filepath.Glob(filepath.Join(dir, "*", "*", "*.mp3"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("mp3 paths: %v %v", paths, err)
	}
	tags, _ := readMeta(paths[0])
	if tags.title != "路过春天 · 01" {
		t.Fatalf("demo title = %q, want UTF-8 Chinese title", tags.title)
	}
}
