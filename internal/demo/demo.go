// Package demo creates a small, realistic-looking test library. Files carry
// real ID3 tags and valid MPEG frame headers but contain only a few KB of
// silence, so hundreds of tracks cost almost nothing on disk.
package demo

import (
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
)

var artists = []string{
	"晨雾乐队", "River Lights", "南风合唱团", "Paper Kites", "旧城电台",
	"Northbound", "雨后书店", "Velvet Hours", "山海邮局", "The Quiet Line",
	"岛屿信号", "午夜公交车",
}

var albums = []string{
	"清晨的公路", "Slow Motion", "旧唱片", "City Lights", "海边散步",
	"After Rain", "给三月的信", "Low Tide", "回声", "Winter Notes",
}

var titleWords = []string{
	"路过春天", "Slow Morning", "一盏路灯", "Paper Moon", "南方的雨",
	"Last Train", "窗边的云", "Blue Hour", "小镇夏天", "Silent Street",
	"海风来信", "Sunday Coffee", "失物招领", "Golden Field", "晚安城市",
	"Neon River", "半熟日落", "Quiet Room", "候车室", "Long Way Home",
}

// Generate writes count fake MP3 files plus a small cover per file.
func Generate(dir string, count int) (int, error) {
	if count <= 0 {
		count = 300
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}
	written := 0
	for i := 0; i < count; i++ {
		artist := artists[i%len(artists)]
		album := albums[(i/3)%len(albums)]
		title := fmt.Sprintf("%s · %02d", titleWords[(i*7)%len(titleWords)], i+1)
		base := fmt.Sprintf("%03d - %s", i+1, safeName(title))
		sub := filepath.Join(dir, safeName(artist), safeName(album))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			return written, err
		}
		path := filepath.Join(sub, base+".mp3")
		durationMS := int64((140 + i%9*17) * 1000)
		data := append(id3v23(title, artist, album, durationMS), silence(70)...)
		if err := os.WriteFile(path, data, 0o644); err != nil {
			return written, err
		}
		cover, err := coverPNG(title)
		if err != nil {
			return written, err
		}
		if err := os.WriteFile(filepath.Join(sub, base+".cover.png"), cover, 0o644); err != nil {
			return written, err
		}
		written++
	}
	return written, nil
}

func safeName(s string) string {
	r := strings.NewReplacer("\\", "_", "/", "_", ":", "_", "*", "_", "?", "_",
		"\"", "_", "<", "_", ">", "_", "|", "_")
	return r.Replace(s)
}

// id3v23 writes a minimal but well-formed ID3v2.3 tag (UTF-8 text frames).
func id3v23(title, artist, album string, durationMS int64) []byte {
	frames := []struct{ id, text string }{
		{"TIT2", title}, {"TPE1", artist}, {"TALB", album},
		{"TLEN", fmt.Sprintf("%d", durationMS)},
	}
	var body strings.Builder
	for _, f := range frames {
		// ID3v2.3 encoding byte: 0 = ISO-8859-1, 3 = UTF-8. Declaring
		// ISO-8859-1 while writing UTF-8 gives readers mojibake for Chinese
		// titles, so pick the encoding that matches the actual bytes.
		enc := byte(0x00)
		for _, r := range f.text {
			if r > 0x7F {
				enc = 0x03
				break
			}
		}
		payload := append([]byte{enc}, []byte(f.text)...)
		payload = append(payload, 0x00)
		var h [10]byte
		copy(h[:4], f.id)
		binary.BigEndian.PutUint32(h[4:8], uint32(len(payload)))
		body.Write(h[:])
		body.Write(payload)
	}
	b := body.String()
	out := []byte{'I', 'D', '3', 0x03, 0x00, 0x00}
	sz := len(b)
	out = append(out, byte((sz>>21)&0x7f), byte((sz>>14)&0x7f), byte((sz>>7)&0x7f), byte(sz&0x7f))
	return append(out, []byte(b)...)
}

// silence returns n MPEG-1 Layer III 128kbps/44.1kHz frames. The header is
// valid; the payload is zeroed, which decodes as near-silence.
func silence(n int) []byte {
	const frameLen = 417 // 144 * 128000 / 44100
	frames := make([]byte, n*frameLen)
	for i := 0; i < n; i++ {
		off := i * frameLen
		frames[off], frames[off+1], frames[off+2], frames[off+3] = 0xFF, 0xFB, 0x90, 0x00
	}
	return frames
}

func coverPNG(seed string) ([]byte, error) {
	var h uint32 = 2166136261
	for i := 0; i < len(seed); i++ {
		h ^= uint32(seed[i])
		h *= 16777619
	}
	img := image.NewRGBA(image.Rect(0, 0, 72, 72))
	base := color.RGBA{uint8(h >> 16), uint8(h >> 8), uint8(h), 255}
	for y := 0; y < 72; y++ {
		for x := 0; x < 72; x++ {
			if (x/9+y/9)%2 == 0 {
				img.Set(x, y, base)
			} else {
				img.Set(x, y, color.RGBA{base.R / 3, base.G / 3, base.B / 3, 255})
			}
		}
	}
	var b strings.Builder
	if err := png.Encode(&writer{&b}, img); err != nil {
		return nil, err
	}
	return []byte(b.String()), nil
}

type writer struct{ b *strings.Builder }

func (w *writer) Write(p []byte) (int, error) { return w.b.Write(p) }
