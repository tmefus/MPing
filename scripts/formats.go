// Tag readers for the two supported audio formats: MP3/ID3 in id3.go and
// FLAC here. Readers are best-effort: a malformed file yields no tags and the
// caller falls back to the file name.
package main

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func readMeta(path string) (tags, *picture) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp3":
		t, p, _ := readID3(path)
		return t, p
	case ".flac":
		return readFLAC(path)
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

// applyVorbisComment parses vendor string + KEY=VALUE list from a FLAC block.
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
