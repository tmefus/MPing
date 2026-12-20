package scanner

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"mping/internal/demo"
	"mping/internal/logx"
	"mping/internal/store"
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

func oggRawPage(serial, seq uint32, granule uint64, flags byte, segs []byte, body []byte) []byte {
	hdr := make([]byte, 27)
	copy(hdr[0:4], "OggS")
	hdr[5] = flags
	binary.LittleEndian.PutUint64(hdr[6:14], granule)
	binary.LittleEndian.PutUint32(hdr[14:18], serial)
	binary.LittleEndian.PutUint32(hdr[18:22], seq)
	hdr[26] = byte(len(segs))
	out := append(hdr, segs...)
	return append(out, body...)
}

func oggPacketPage(serial, seq uint32, granule uint64, flags byte, packet []byte) []byte {
	var segs []byte
	rem := len(packet)
	for rem >= 255 {
		segs = append(segs, 255)
		rem -= 255
	}
	segs = append(segs, byte(rem))
	return oggRawPage(serial, seq, granule, flags, segs, packet)
}

func vorbisIdent(rate uint32) []byte {
	p := make([]byte, 30)
	p[0] = 0x01
	copy(p[1:7], "vorbis")
	p[11] = 2
	binary.LittleEndian.PutUint32(p[12:16], rate)
	return p
}

func TestReadOggVorbis(t *testing.T) {
	serial := uint32(7)
	var data []byte
	data = append(data, oggPacketPage(serial, 0, 0, 0x02, vorbisIdent(44100))...)
	data = append(data, oggPacketPage(serial, 1, 0, 0x00,
		append([]byte("\x03vorbis"), vorbisComment("enc", [][2]string{
			{"title", "Slow Morning"}, {"ARTIST", "River Lights"}, {"ALBUM", "After Rain"},
		})...))...)
	data = append(data, oggPacketPage(serial, 2, 44100*5, 0x00, []byte{1, 2, 3, 4})...)
	data = append(data, oggPacketPage(serial, 3, 44100*10, 0x04, []byte{5, 6, 7})...)
	path := writeTemp(t, "song.ogg", data)

	tags, _ := readMeta(path)
	if tags.title != "Slow Morning" || tags.artist != "River Lights" || tags.album != "After Rain" {
		t.Fatalf("ogg tags = %+v", tags)
	}
	if tags.durationMS != 10000 {
		t.Fatalf("ogg duration = %d ms, want 10000", tags.durationMS)
	}
}

func TestReadOggOpusWithCommentSplitAcrossPages(t *testing.T) {
	serial := uint32(42)
	head := make([]byte, 19)
	copy(head, "OpusHead")
	head[8] = 1
	head[9] = 2
	binary.LittleEndian.PutUint32(head[12:16], 48000)

	longTitle := bytes.Repeat([]byte("a"), 400)
	comment := append([]byte("OpusTags"), vorbisComment("libopus", [][2]string{
		{"TITLE", string(longTitle)}, {"ARTIST", "山海邮局"},
	})...)
	if len(comment) <= 255 {
		t.Fatalf("test comment too short to span pages: %d", len(comment))
	}

	var data []byte
	data = append(data, oggPacketPage(serial, 0, 0, 0x02, head)...)
	// First page of the comment packet only carries its first 255 bytes.
	data = append(data, oggRawPage(serial, 1, 0, 0x00, []byte{255}, comment[:255])...)
	data = append(data, oggPacketPage(serial, 2, 0, 0x01, comment[255:])...)
	data = append(data, oggPacketPage(serial, 3, 48000*4, 0x04, []byte{9, 9})...)
	path := writeTemp(t, "song.opus.ogg", data)

	tags, _ := readMeta(path)
	if tags.title != string(longTitle) || tags.artist != "山海邮局" {
		t.Fatalf("opus tags = title %d chars, artist %q", len(tags.title), tags.artist)
	}
	if tags.durationMS != 4000 {
		t.Fatalf("opus duration = %d ms, want 4000", tags.durationMS)
	}
}

func atom(typ string, payload ...[]byte) []byte {
	body := bytes.Join(payload, nil)
	out := make([]byte, 8, 8+len(body))
	binary.BigEndian.PutUint32(out[:4], uint32(8+len(body)))
	copy(out[4:8], typ)
	return append(out, body...)
}

func mp4Data(kind byte, payload []byte) []byte {
	vf := make([]byte, 8)
	vf[3] = kind
	return atom("data", vf, payload)
}

func mvhdV0(timescale, duration uint32) []byte {
	b := make([]byte, 100)
	binary.BigEndian.PutUint32(b[12:16], timescale)
	binary.BigEndian.PutUint32(b[16:20], duration)
	return atom("mvhd", b)
}

func m4aFile(title, artist, album string, ts, dur uint32, cover []byte) []byte {
	ilst := atom("ilst",
		atom("\xa9nam", mp4Data(1, []byte(title))),
		atom("\xa9ART", mp4Data(1, []byte(artist))),
		atom("\xa9alb", mp4Data(1, []byte(album))),
		atom("covr", mp4Data(13, cover)),
	)
	meta := atom("meta", make([]byte, 4), atom("hdlr", make([]byte, 24)), ilst)
	moov := atom("moov", mvhdV0(ts, dur), atom("udta", meta))
	out := atom("ftyp", []byte("M4A \x00\x00\x00\x00M4A mp42isom"))
	return append(out, moov...)
}

func TestReadM4ATagsDurationAndCover(t *testing.T) {
	path := writeTemp(t, "song.m4a", m4aFile("Paper Moon", "Paper Kites", "City Lights", 1000, 123456, jpegStub))
	tags, pic := readMeta(path)
	if tags.title != "Paper Moon" || tags.artist != "Paper Kites" || tags.album != "City Lights" {
		t.Fatalf("m4a tags = %+v", tags)
	}
	if tags.durationMS != 123456 {
		t.Fatalf("m4a duration = %d ms, want 123456", tags.durationMS)
	}
	if pic == nil || pic.mime != "image/jpeg" || !bytes.Equal(pic.data, jpegStub) {
		t.Fatalf("m4a cover = %+v", pic)
	}
}

func wavFile(byteRate uint32, dataSize int, info [][2]string) []byte {
	var body bytes.Buffer
	body.WriteString("WAVE")
	fmtChunk := make([]byte, 16)
	binary.LittleEndian.PutUint16(fmtChunk[0:2], 1)
	binary.LittleEndian.PutUint16(fmtChunk[2:4], 2)
	binary.LittleEndian.PutUint32(fmtChunk[4:8], 44100)
	binary.LittleEndian.PutUint32(fmtChunk[8:12], byteRate)
	binary.LittleEndian.PutUint16(fmtChunk[12:14], 4)
	binary.LittleEndian.PutUint16(fmtChunk[14:16], 16)
	body.WriteString("fmt ")
	body.Write(le32(16))
	body.Write(fmtChunk)
	body.WriteString("data")
	body.Write(le32(uint32(dataSize)))
	body.Write(make([]byte, dataSize))

	var infoBody bytes.Buffer
	infoBody.WriteString("INFO")
	for _, kv := range info {
		v := append([]byte(kv[1]), 0)
		infoBody.WriteString(kv[0])
		infoBody.Write(le32(uint32(len(v))))
		infoBody.Write(v)
		if len(v)%2 == 1 {
			infoBody.WriteByte(0)
		}
	}
	body.WriteString("LIST")
	body.Write(le32(uint32(infoBody.Len())))
	body.Write(infoBody.Bytes())

	out := append([]byte("RIFF"), le32(uint32(body.Len()))...)
	return append(out, body.Bytes()...)
}

func TestReadWAVDurationAndInfoTags(t *testing.T) {
	path := writeTemp(t, "song.wav", wavFile(176400, 352800, [][2]string{
		{"INAM", "窗边的云"}, {"IART", "雨后书店"}, {"IPRD", "回声"},
	}))
	tags, _ := readMeta(path)
	if tags.title != "窗边的云" || tags.artist != "雨后书店" || tags.album != "回声" {
		t.Fatalf("wav tags = %+v", tags)
	}
	if tags.durationMS != 2000 {
		t.Fatalf("wav duration = %d ms, want 2000", tags.durationMS)
	}
}

func adtsFrames(n, payloadLen int, srIdx int) []byte {
	frameLen := 7 + payloadLen
	var out []byte
	for i := 0; i < n; i++ {
		h := []byte{
			0xFF,
			0xF1,
			byte(1<<6 | (srIdx&0x0F)<<2),
			byte(2<<6 | (frameLen>>11)&0x03),
			byte(frameLen >> 3),
			byte((frameLen&7)<<5 | 0x1F),
			0xFC,
		}
		out = append(out, h...)
		out = append(out, make([]byte, payloadLen)...)
	}
	return out
}

func TestReadADTSDuration(t *testing.T) {
	path := writeTemp(t, "song.aac", adtsFrames(10, 100, 4)) // 44100 Hz, 10 frames
	tags, _ := readMeta(path)
	want := int64(10*1024*1000) / 44100
	if tags.durationMS != want {
		t.Fatalf("adts duration = %d ms, want %d", tags.durationMS, want)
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
	st, err := store.Open(filepath.Join(dir, "data", "mping.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sc := New(lib, st, logx.New())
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
	if _, err := demo.Generate(dir, 1); err != nil {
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
