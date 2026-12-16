//go:build ignore

// icon.go draws the app icon: the cairn stones on a granite tile.
// Run from the repo root: go run desktop/build/icon.go desktop/build/appicon.png
package main

import (
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
)

type stone struct {
	cx, cy, rx, ry float64
	c              [3]float64
}

func main() {
	const N = 1024
	img := image.NewNRGBA(image.Rect(0, 0, N, N))
	// macOS icon grid: an 824px tile centred on the 1024px canvas.
	const inset, size, radius = 100.0, 824.0, 186.0
	scale := 19.0 // favicon units (32-unit box) to pixels
	ox, oy := 512-16*scale, 520-16.5*scale
	stones := []stone{
		{16, 26, 13, 4.5, [3]float64{0x76, 0x7c, 0x80}},
		{15.5, 18, 9, 3.4, [3]float64{0x97, 0x9c, 0x9e}},
		{16.5, 11, 5.6, 2.6, [3]float64{0xb8, 0xb1, 0xa5}},
		{17.5, 4.8, 2.6, 2.6, [3]float64{0xc9, 0xd9, 0x6b}},
	}
	const ss = 4
	for py := 0; py < N; py++ {
		for px := 0; px < N; px++ {
			var r, g, b, a float64
			for sy := 0; sy < ss; sy++ {
				for sx := 0; sx < ss; sx++ {
					x := float64(px) + (float64(sx)+0.5)/ss
					y := float64(py) + (float64(sy)+0.5)/ss
					if !inRoundRect(x, y, inset, inset, size, size, radius) {
						continue
					}
					// granite, lighter at the top
					t := (y - inset) / size
					c := [3]float64{29 - 10*t, 34 - 11*t, 38 - 12*t}
					for _, s := range stones {
						cx, cy := ox+s.cx*scale, oy+s.cy*scale
						rx, ry := s.rx*scale, s.ry*scale
						dx, dy := (x-cx)/rx, (y-cy)/ry
						if dx*dx+dy*dy <= 1 {
							shade := 1.12 - 0.24*((y-(cy-ry))/(2*ry))
							c = [3]float64{s.c[0] * shade, s.c[1] * shade, s.c[2] * shade}
						}
					}
					r += c[0]
					g += c[1]
					b += c[2]
					a++
				}
			}
			if a == 0 {
				continue
			}
			img.SetNRGBA(px, py, color.NRGBA{clamp(r / a), clamp(g / a), clamp(b / a), uint8(math.Round(255 * a / ss / ss))})
		}
	}
	f, err := os.Create(os.Args[1])
	if err != nil {
		panic(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		panic(err)
	}
}

func inRoundRect(x, y, l, t, w, h, r float64) bool {
	if x < l || y < t || x > l+w || y > t+h {
		return false
	}
	cx := math.Max(l+r, math.Min(x, l+w-r))
	cy := math.Max(t+r, math.Min(y, t+h-r))
	return (x-cx)*(x-cx)+(y-cy)*(y-cy) <= r*r
}

func clamp(v float64) uint8 { return uint8(math.Max(0, math.Min(255, math.Round(v)))) }
