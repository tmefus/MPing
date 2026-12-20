package tray

import (
	"encoding/binary"
	"image"
	"image/color"
)

// Callbacks are the few actions exposed in the tray menu. Stop, when set, is
// closed by the caller to shut the tray down from outside (Ctrl+C, or the
// HTTP service failing).
type Callbacks struct {
	Address    string
	Open       func()
	Regenerate func()
	Scan       func()
	Exit       func()
	Stop       <-chan struct{}
}

// Icon builds a 32x32 32bpp ICO at runtime so no binary asset is needed.
func Icon() []byte {
	const w, h = 32, 32
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.RGBA{R: 37, G: 99, B: 235, A: 255}
			if x < 6 || y < 6 || x >= w-6 || y >= h-6 {
				c = color.RGBA{R: 239, G: 243, B: 255, A: 0}
			} else if (x-6)/4+(y-6)/4 >= 5 {
				c = color.RGBA{R: 255, G: 255, B: 255, A: 255}
			}
			img.Set(x, y, c)
		}
	}

	dib := make([]byte, 40+w*h*4+(w*h/8))
	binary.LittleEndian.PutUint32(dib[0:4], 40)
	binary.LittleEndian.PutUint32(dib[4:8], w)
	binary.LittleEndian.PutUint32(dib[8:12], h*2)
	binary.LittleEndian.PutUint16(dib[12:14], 1)
	binary.LittleEndian.PutUint16(dib[14:16], 32)
	// BI_RGB ignores biSizeImage; leaving it zero matches standard ICO files.
	binary.LittleEndian.PutUint32(dib[20:24], 0)
	off := 40
	for y := h - 1; y >= 0; y-- {
		for x := 0; x < w; x++ {
			r, g, b, a := img.At(x, y).RGBA()
			dib[off], dib[off+1], dib[off+2], dib[off+3] = byte(b>>8), byte(g>>8), byte(r>>8), byte(a>>8)
			off += 4
		}
	}
	// AND mask stays zero (fully opaque where alpha says so).

	out := make([]byte, 6+16)
	binary.LittleEndian.PutUint16(out[2:4], 1) // type: icon
	binary.LittleEndian.PutUint16(out[4:6], 1) // exactly one image
	out[6], out[7] = w, h
	binary.LittleEndian.PutUint16(out[10:12], 1)
	binary.LittleEndian.PutUint16(out[12:14], 32)
	binary.LittleEndian.PutUint32(out[14:18], uint32(len(dib)))
	binary.LittleEndian.PutUint32(out[18:22], 22)
	return append(out, dib...)
}
