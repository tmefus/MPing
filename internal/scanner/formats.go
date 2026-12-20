// Multi-format tag readers. MP3/ID3 lives in id3.go; this file covers the
// other containers the scanner accepts: FLAC, Ogg (Vorbis/Opus), MP4/M4A,
// WAV and raw ADTS AAC. Every reader is best-effort: a malformed file simply
// yields no tags and the caller falls back to the file name.
package scanner

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// readMeta picks a parser by extension (and content where the extension is
// ambiguous).
func readMeta(path string) (tags, *picture) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp3":
		t, p, _ := readID3(path)
		return t, p
	case ".flac":
		return readFLAC(path)
	case ".ogg":
		return readOgg(path)
	case ".m4a", ".mp4", ".m4b":
		return readMP4(path)
	case ".aac":
		if isMP4(path) {
			return readMP4(path)
		}
		return readADTS(path)
	case ".wav":
		return readWAV(path)
	}
	return tags{}, nil
}

func decodeLatin1(b []byte) string {
	r := make([]rune, len(b))
	for i, c := range b {
		r[i] = rune(c)
	}
	return string(r)
}

func sniffImageMIME(b []byte) string {
	switch {
	case len(b) > 8 && string(b[:8]) == "\x89PNG\r\n\x1a\n":
		return "image/png"
	case len(b) > 3 && b[0] == 0xFF && b[1] == 0xD8:
		return "image/jpeg"
	case len(b) > 4 && string(b[:4]) == "GIF8":
		return "image/gif"
	case len(b) > 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return "image/webp"
	}
	return "image/jpeg"
}

// ------------------------------------------------------------------- FLAC

func readFLAC(path string) (tags, *picture) {
	var t tags
	var pic *picture
	f, err := os.Open(path)
	if err != nil {
		return t, nil
	}
	defer f.Close()
	sig := make([]byte, 4)
	if _, err := io.ReadFull(f, sig); err != nil || string(sig) != "fLaC" {
		return t, nil
	}
	br := bufio.NewReaderSize(f, 64*1024)
	for {
		bh := make([]byte, 4)
		if _, err := io.ReadFull(br, bh); err != nil {
			break
		}
		last := bh[0]&0x80 != 0
		blockType := bh[0] & 0x7f
		length := int(bh[1])<<16 | int(bh[2])<<8 | int(bh[3])
		if length < 0 || length > 32*1024*1024 {
			break
		}
		body := make([]byte, length)
		if _, err := io.ReadFull(br, body); err != nil {
			break
		}
		switch blockType {
		case 0: // STREAMINFO: 20-bit sample rate + 36-bit total samples
			if len(body) >= 18 {
				v := binary.BigEndian.Uint64(body[10:18])
				rate := uint32(v>>44) & 0xFFFFF
				total := v & (1<<36 - 1)
				if rate > 0 && total > 0 {
					t.durationMS = int64(total) * 1000 / int64(rate)
				}
			}
		case 2: // VORBIS_COMMENT
			applyVorbisComment(body, &t, &pic)
		case 6: // PICTURE
			if pic == nil {
				if p := parseFLACPicture(body); p != nil {
					pic = p
				}
			}
		}
		if last {
			break
		}
	}
	return t, pic
}

// parseFLACPicture decodes a FLAC METADATA_BLOCK_PICTURE body (also embedded
// base64 in Vorbis comments).
func parseFLACPicture(b []byte) *picture {
	if len(b) < 8 {
		return nil
	}
	off := 4 // picture type
	mimeLen := int(binary.BigEndian.Uint32(b[off : off+4]))
	off += 4
	if mimeLen < 0 || off+mimeLen+4 > len(b) {
		return nil
	}
	mime := string(b[off : off+mimeLen])
	off += mimeLen
	descLen := int(binary.BigEndian.Uint32(b[off : off+4]))
	off += 4
	if descLen < 0 || off+descLen+20 > len(b) {
		return nil
	}
	off += descLen + 16 // width, height, depth, colors
	dataLen := int(binary.BigEndian.Uint32(b[off : off+4]))
	off += 4
	if dataLen <= 0 || off+dataLen > len(b) {
		return nil
	}
	data := append([]byte(nil), b[off:off+dataLen]...)
	if mime == "" {
		mime = sniffImageMIME(data)
	}
	return &picture{mime: mime, data: data}
}

// applyVorbisComment parses vendor string + KEY=VALUE list. b must point at
// the vendor length field (Ogg callers strip the packet-type prefix).
func applyVorbisComment(b []byte, t *tags, pic **picture) {
	if len(b) < 8 {
		return
	}
	vendorLen := int(binary.LittleEndian.Uint32(b[0:4]))
	if vendorLen < 0 || 4+vendorLen+4 > len(b) {
		return
	}
	off := 4 + vendorLen
	count := int(binary.LittleEndian.Uint32(b[off : off+4]))
	off += 4
	for i := 0; i < count; i++ {
		if off+4 > len(b) {
			return
		}
		n := int(binary.LittleEndian.Uint32(b[off : off+4]))
		off += 4
		if n < 0 || off+n > len(b) {
			return
		}
		entry := string(b[off : off+n])
		off += n
		eq := strings.IndexByte(entry, '=')
		if eq <= 0 {
			continue
		}
		key := strings.ToUpper(strings.TrimSpace(entry[:eq]))
		val := strings.TrimSpace(entry[eq+1:])
		if val == "" {
			continue
		}
		switch key {
		case "TITLE":
			if t.title == "" {
				t.title = val
			}
		case "ARTIST":
			if t.artist == "" {
				t.artist = val
			}
		case "ALBUM":
			if t.album == "" {
				t.album = val
			}
		case "METADATA_BLOCK_PICTURE":
			if *pic == nil {
				if raw, err := base64.StdEncoding.DecodeString(val); err == nil {
					*pic = parseFLACPicture(raw)
				}
			}
		case "COVERART":
			if *pic == nil {
				if raw, err := base64.StdEncoding.DecodeString(val); err == nil && len(raw) > 0 {
					*pic = &picture{mime: sniffImageMIME(raw), data: raw}
				}
			}
		}
	}
}

// -------------------------------------------------------------------- Ogg

func readOgg(path string) (tags, *picture) {
	var t tags
	var pic *picture
	f, err := os.Open(path)
	if err != nil {
		return t, nil
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 64*1024)

	var serial uint32
	haveStream := false
	var rate uint32
	var lastGranule uint64
	packet := make([]byte, 0, 4096)
	packetIndex := 0

	for {
		hdr := make([]byte, 27)
		if _, err := io.ReadFull(br, hdr); err != nil {
			break
		}
		if string(hdr[:4]) != "OggS" {
			break
		}
		segs := make([]byte, int(hdr[26]))
		if _, err := io.ReadFull(br, segs); err != nil {
			break
		}
		bodyLen := 0
		for _, s := range segs {
			bodyLen += int(s)
		}
		body := make([]byte, bodyLen)
		if _, err := io.ReadFull(br, body); err != nil {
			break
		}
		pageGran := binary.LittleEndian.Uint64(hdr[6:14])
		pageSerial := binary.LittleEndian.Uint32(hdr[14:18])
		if !haveStream {
			if hdr[5]&0x02 == 0 { // a logical stream must start with a BOS page
				continue
			}
			serial = pageSerial
			haveStream = true
		}
		if pageSerial != serial {
			continue
		}
		off := 0
		for _, s := range segs {
			n := int(s)
			if len(packet)+n > 16*1024*1024 {
				return t, pic
			}
			packet = append(packet, body[off:off+n]...)
			off += n
			if n == 255 {
				continue
			}
			switch packetIndex {
			case 0:
				if len(packet) >= 16 && bytes.HasPrefix(packet, []byte("\x01vorbis")) {
					rate = binary.LittleEndian.Uint32(packet[12:16])
				} else if bytes.HasPrefix(packet, []byte("OpusHead")) {
					rate = 48000
				}
			case 1:
				switch {
				case bytes.HasPrefix(packet, []byte("\x03vorbis")):
					applyVorbisComment(packet[7:], &t, &pic)
				case bytes.HasPrefix(packet, []byte("OpusTags")):
					applyVorbisComment(packet[8:], &t, &pic)
				}
			}
			packet = packet[:0]
			packetIndex++
		}
		if pageGran != ^uint64(0) {
			lastGranule = pageGran
		}
		if packetIndex >= 2 {
			// Identification and comment headers are in; stop reading the
			// media stream and take the final granule from the tail instead.
			break
		}
	}

	if haveStream && rate > 0 {
		granule := oggLastGranule(f, serial)
		if granule == 0 {
			granule = lastGranule
		}
		if granule > 0 {
			t.durationMS = int64(granule) * 1000 / int64(rate)
		}
	}
	return t, pic
}

// oggLastGranule finds the last page of the stream in the file tail. Reading
// the whole file to find the final granule would be wasteful for large files.
func oggLastGranule(f *os.File, serial uint32) uint64 {
	st, err := f.Stat()
	if err != nil {
		return 0
	}
	size := st.Size()
	win := int64(128 * 1024)
	if win > size {
		win = size
	}
	if win < 27 {
		return 0
	}
	buf := make([]byte, win)
	if _, err := f.ReadAt(buf, size-win); err != nil && err != io.EOF {
		return 0
	}
	for i := len(buf) - 27; i >= 0; i-- {
		if buf[i] != 'O' || buf[i+1] != 'g' || buf[i+2] != 'g' || buf[i+3] != 'S' {
			continue
		}
		if binary.LittleEndian.Uint32(buf[i+14:i+18]) != serial {
			continue
		}
		if g := binary.LittleEndian.Uint64(buf[i+6 : i+14]); g != ^uint64(0) {
			return g
		}
	}
	return 0
}

// -------------------------------------------------------------------- MP4

type mp4State struct {
	tags    tags
	pic     *picture
	scale   uint32
	dur     uint64
	haveDur bool
}

func isMP4(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var hdr [12]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return false
	}
	return string(hdr[4:8]) == "ftyp"
}

func readMP4(path string) (tags, *picture) {
	var st mp4State
	f, err := os.Open(path)
	if err != nil {
		return st.tags, nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return st.tags, nil
	}
	mp4Walk(f, 0, info.Size(), 0, &st)
	if st.haveDur && st.scale > 0 && st.dur > 0 {
		st.tags.durationMS = int64(st.dur) * 1000 / int64(st.scale)
	}
	return st.tags, st.pic
}

func mp4Walk(r io.ReaderAt, start, end int64, depth int, st *mp4State) {
	if depth > 6 {
		return
	}
	off := start
	for off+8 <= end {
		var hdr [8]byte
		if _, err := r.ReadAt(hdr[:], off); err != nil {
			return
		}
		size := int64(binary.BigEndian.Uint32(hdr[:4]))
		typ := string(hdr[4:8])
		hdrLen := int64(8)
		if size == 1 {
			var ext [8]byte
			if _, err := r.ReadAt(ext[:], off+8); err != nil {
				return
			}
			size = int64(binary.BigEndian.Uint64(ext[:]))
			hdrLen = 16
		} else if size == 0 {
			size = end - off
		}
		if size < hdrLen || off+size > end {
			return
		}
		body, bodyEnd := off+hdrLen, off+size
		switch typ {
		case "moov", "udta":
			mp4Walk(r, body, bodyEnd, depth+1, st)
		case "meta":
			// Usually a full box (4-byte version/flags), but some writers omit it.
			var peek [8]byte
			if body+8 <= bodyEnd {
				if _, err := r.ReadAt(peek[:], body); err == nil && string(peek[4:8]) == "hdlr" {
					mp4Walk(r, body, bodyEnd, depth+1, st)
				} else {
					mp4Walk(r, body+4, bodyEnd, depth+1, st)
				}
			}
		case "ilst":
			mp4ReadIlst(r, body, bodyEnd, st)
		case "mvhd":
			mp4ReadMvhd(r, body, bodyEnd, st)
		}
		off += size
	}
}

func mp4ReadMvhd(r io.ReaderAt, body, end int64, st *mp4State) {
	n := end - body
	if n > 32 {
		n = 32
	}
	if n < 20 {
		return
	}
	b := make([]byte, n)
	if _, err := r.ReadAt(b, body); err != nil && err != io.EOF {
		return
	}
	if b[0] == 1 {
		if n < 32 {
			return
		}
		scale := binary.BigEndian.Uint32(b[20:24])
		dur := binary.BigEndian.Uint64(b[24:32])
		if scale > 0 {
			st.scale, st.dur, st.haveDur = scale, dur, true
		}
		return
	}
	scale := binary.BigEndian.Uint32(b[12:16])
	dur := uint64(binary.BigEndian.Uint32(b[16:20]))
	if scale > 0 {
		st.scale, st.dur, st.haveDur = scale, dur, true
	}
}

func mp4ReadIlst(r io.ReaderAt, start, end int64, st *mp4State) {
	off := start
	for off+8 <= end {
		var hdr [8]byte
		if _, err := r.ReadAt(hdr[:], off); err != nil {
			return
		}
		size := int64(binary.BigEndian.Uint32(hdr[:4]))
		if size < 8 || off+size > end {
			return
		}
		mp4ReadItem(r, off+8, off+size, string(hdr[4:8]), st)
		off += size
	}
}

func mp4ReadItem(r io.ReaderAt, start, end int64, typ string, st *mp4State) {
	off := start
	for off+8 <= end {
		var hdr [8]byte
		if _, err := r.ReadAt(hdr[:], off); err != nil {
			return
		}
		size := int64(binary.BigEndian.Uint32(hdr[:4]))
		if size < 8 || off+size > end {
			return
		}
		if string(hdr[4:8]) != "data" {
			off += size
			continue
		}
		// data atom: 8-byte header, 4-byte version/flags (low byte = type),
		// 4-byte locale, then the payload.
		payloadLen := size - 16
		if payloadLen <= 0 {
			return
		}
		var meta [8]byte
		if _, err := r.ReadAt(meta[:], off+8); err != nil {
			return
		}
		payload := make([]byte, payloadLen)
		if _, err := r.ReadAt(payload, off+16); err != nil && err != io.EOF {
			return
		}
		switch typ {
		case "\xa9nam":
			if st.tags.title == "" {
				st.tags.title = strings.TrimSpace(string(payload))
			}
		case "\xa9ART":
			if st.tags.artist == "" {
				st.tags.artist = strings.TrimSpace(string(payload))
			}
		case "\xa9alb":
			if st.tags.album == "" {
				st.tags.album = strings.TrimSpace(string(payload))
			}
		case "covr":
			if st.pic == nil {
				mime := sniffImageMIME(payload)
				switch meta[3] {
				case 13:
					mime = "image/jpeg"
				case 14:
					mime = "image/png"
				}
				st.pic = &picture{mime: mime, data: payload}
			}
		}
		return
	}
}

// -------------------------------------------------------------------- WAV

func readWAV(path string) (tags, *picture) {
	var t tags
	f, err := os.Open(path)
	if err != nil {
		return t, nil
	}
	defer f.Close()
	var hdr [12]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return t, nil
	}
	if string(hdr[:4]) != "RIFF" || string(hdr[8:12]) != "WAVE" {
		return t, nil
	}
	var byteRate uint32
	var dataSize int64
	for {
		var ch [8]byte
		if _, err := io.ReadFull(f, ch[:]); err != nil {
			break
		}
		id := string(ch[:4])
		size := int64(binary.LittleEndian.Uint32(ch[4:8]))
		skip := size + size%2
		switch id {
		case "fmt ":
			if size > 1024 || size < 12 {
				if _, err := f.Seek(skip, io.SeekCurrent); err != nil {
					return t, nil
				}
				continue
			}
			buf := make([]byte, size)
			if _, err := io.ReadFull(f, buf); err != nil {
				return t, nil
			}
			byteRate = binary.LittleEndian.Uint32(buf[8:12])
			if size%2 == 1 {
				if _, err := f.Seek(1, io.SeekCurrent); err != nil {
					return t, nil
				}
			}
		case "data":
			dataSize = size
			if _, err := f.Seek(skip, io.SeekCurrent); err != nil {
				return t, nil
			}
		case "LIST":
			if size < 4 || size > 1024*1024 {
				if _, err := f.Seek(skip, io.SeekCurrent); err != nil {
					return t, nil
				}
				continue
			}
			buf := make([]byte, size)
			if _, err := io.ReadFull(f, buf); err != nil {
				return t, nil
			}
			readWAVInfo(buf, &t)
			if size%2 == 1 {
				if _, err := f.Seek(1, io.SeekCurrent); err != nil {
					return t, nil
				}
			}
		default:
			if _, err := f.Seek(skip, io.SeekCurrent); err != nil {
				return t, nil
			}
		}
	}
	if byteRate > 0 && dataSize > 0 {
		t.durationMS = dataSize * 1000 / int64(byteRate)
	}
	return t, nil
}

func readWAVInfo(b []byte, t *tags) {
	if len(b) < 4 || string(b[:4]) != "INFO" {
		return
	}
	off := 4
	for off+8 <= len(b) {
		id := string(b[off : off+4])
		size := int(binary.LittleEndian.Uint32(b[off+4 : off+8]))
		off += 8
		if size < 0 || off+size > len(b) {
			return
		}
		val := strings.TrimSpace(strings.TrimRight(string(b[off:off+size]), "\x00"))
		off += size + size%2
		switch id {
		case "INAM":
			if t.title == "" {
				t.title = val
			}
		case "IART":
			if t.artist == "" {
				t.artist = val
			}
		case "IPRD":
			if t.album == "" {
				t.album = val
			}
		}
	}
}

// ------------------------------------------------------------- ADTS AAC

var adtsRates = [...]int{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}

// readADTS walks the raw AAC frame chain: each 7-byte header carries the frame
// length and sample rate, so counting frames yields an exact duration.
func readADTS(path string) (tags, *picture) {
	var t tags
	f, err := os.Open(path)
	if err != nil {
		return t, nil
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 64*1024)
	rate, frames := 0, 0
	for {
		var h [7]byte
		if _, err := io.ReadFull(br, h[:]); err != nil {
			break
		}
		if h[0] != 0xFF || h[1]&0xF0 != 0xF0 || h[1]&0x06 != 0 {
			break
		}
		srIdx := int(h[2]>>2) & 0x0F
		if srIdx >= len(adtsRates) {
			break
		}
		if rate == 0 {
			rate = adtsRates[srIdx]
		}
		frameLen := int(h[3]&0x03)<<11 | int(h[4])<<3 | int(h[5])>>5
		if frameLen < 7 {
			break
		}
		if _, err := io.CopyN(io.Discard, br, int64(frameLen-7)); err != nil {
			break
		}
		frames++
	}
	if rate > 0 && frames > 0 {
		t.durationMS = int64(frames) * 1024 * 1000 / int64(rate)
	}
	return t, nil
}
