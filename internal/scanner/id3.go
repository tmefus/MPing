package scanner

import (
	"bytes"
	"encoding/binary"
	"os"
	"strings"
	"unicode/utf16"
)

type tags struct {
	title, artist, album string
	durationMS           int64
}

type picture struct {
	mime string
	data []byte
}

// readID3 supports ID3v2.3/v2.4 text frames, APIC and a v1 fallback. Unknown
// or malformed frames are skipped rather than failing the whole scan.
func readID3(path string) (tags, *picture, error) {
	var t tags
	var pic *picture
	f, err := os.Open(path)
	if err != nil {
		return t, nil, err
	}
	defer f.Close()

	hdr := make([]byte, 10)
	if _, err := f.Read(hdr); err != nil {
		return t, nil, err
	}
	if string(hdr[:3]) == "ID3" {
		ver := hdr[3]
		size := synchsafe(hdr[6:10])
		if size > 32*1024*1024 {
			size = 32 * 1024 * 1024
		}
		body := make([]byte, size)
		if _, err := f.Read(body); err != nil && len(body) > 0 {
			return t, nil, err
		}
		for i := 0; i+10 <= len(body); {
			id := string(body[i : i+4])
			if id == "\x00\x00\x00\x00" {
				break
			}
			var frameSize int
			if ver == 4 {
				frameSize = synchsafe(body[i+4 : i+8])
			} else {
				frameSize = int(binary.BigEndian.Uint32(body[i+4 : i+8]))
			}
			end := i + 10 + frameSize
			if frameSize <= 0 || end > len(body) {
				break
			}
			data := body[i+10 : end]
			switch {
			case id == "TIT2":
				t.title = textFrame(data)
			case id == "TPE1":
				t.artist = textFrame(data)
			case id == "TALB":
				t.album = textFrame(data)
			case id == "TLEN":
				digits := strings.Map(func(r rune) rune {
					if r >= '0' && r <= '9' {
						return r
					}
					return -1
				}, textFrame(data))
				var ms int64
				for _, r := range digits {
					ms = ms*10 + int64(r-'0')
				}
				t.durationMS = ms
			case id == "APIC" && pic == nil:
				pic = parseAPIC(data)
			}
			i = end
		}
	}

	// ID3v1 fills only fields still empty.
	if t.title == "" || t.artist == "" || t.album == "" {
		info, err := f.Stat()
		if err == nil && info.Size() >= 128 {
			if _, err := f.Seek(-128, 2); err == nil {
				v1 := make([]byte, 128)
				if n, _ := f.Read(v1); n == 128 && string(v1[:3]) == "TAG" {
					clean := func(a []byte) string {
						s := strings.TrimRight(string(a), "\x00 ")
						return strings.TrimSpace(s)
					}
					if t.title == "" {
						t.title = clean(v1[3:33])
					}
					if t.artist == "" {
						t.artist = clean(v1[33:63])
					}
					if t.album == "" {
						t.album = clean(v1[63:93])
					}
				}
			}
		}
	}
	return t, pic, nil
}

func synchsafe(b []byte) int {
	return int(b[0])<<21 | int(b[1])<<14 | int(b[2])<<7 | int(b[3])
}

func textFrame(data []byte) string {
	if len(data) == 0 {
		return ""
	}
	enc := data[0]
	raw := data[1:]
	switch enc {
	case 0x00: // ISO-8859-1
		if i := bytes.IndexByte(raw, 0); i >= 0 {
			raw = raw[:i]
		}
		return strings.TrimSpace(decodeLatin1(raw))
	case 0x03: // UTF-8
		if i := bytes.IndexByte(raw, 0); i >= 0 {
			raw = raw[:i]
		}
		return strings.TrimSpace(string(raw))
	case 0x01, 0x02:
		if len(raw) >= 2 && raw[0] == 0xFF && raw[1] == 0xFE {
			raw = raw[2:]
			return utf16LE(raw)
		}
		if len(raw) >= 2 && raw[0] == 0xFE && raw[1] == 0xFF {
			raw = raw[2:]
			return utf16BE(raw)
		}
		if enc == 0x01 {
			return utf16LE(raw)
		}
		return utf16BE(raw)
	}
	return strings.TrimSpace(string(raw))
}

func utf16LE(b []byte) string {
	if len(b)%2 != 0 {
		b = b[:len(b)-1]
	}
	u := make([]uint16, 0, len(b)/2)
	for i := 0; i < len(b); i += 2 {
		u = append(u, binary.LittleEndian.Uint16(b[i:i+2]))
	}
	return strings.TrimRight(string(utf16.Decode(u)), "\x00")
}

func utf16BE(b []byte) string {
	if len(b)%2 != 0 {
		b = b[:len(b)-1]
	}
	u := make([]uint16, 0, len(b)/2)
	for i := 0; i < len(b); i += 2 {
		u = append(u, binary.BigEndian.Uint16(b[i:i+2]))
	}
	return strings.TrimRight(string(utf16.Decode(u)), "\x00")
}

func parseAPIC(data []byte) *picture {
	if len(data) < 4 {
		return nil
	}
	enc := data[0]
	idx := 1
	for idx < len(data) && data[idx] != 0 {
		idx++
	}
	if idx >= len(data) {
		return nil
	}
	mime := string(data[1:idx])
	idx++ // picture type
	// description terminator depends on encoding
	if enc == 0x01 || enc == 0x02 {
		for idx+1 < len(data) && !(data[idx] == 0 && data[idx+1] == 0) {
			idx += 2
		}
		idx += 2
	} else {
		for idx < len(data) && data[idx] != 0 {
			idx++
		}
		idx++
	}
	if idx >= len(data) || len(data)-idx < 16 {
		return nil
	}
	return &picture{mime: mime, data: append([]byte(nil), data[idx:]...)}
}
