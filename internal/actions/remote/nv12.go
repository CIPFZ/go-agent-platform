package remote

import (
	"image"
	"runtime"
	"sync"
)

// nv12 is a picture in the layout H.264 encoders take: full-size luma
// followed by half-size interleaved chroma. It is kept between frames so
// that only what changed on the desktop is converted.
type nv12 struct {
	w, h int // even
	pix  []byte
}

func newNV12(w, h int) *nv12 {
	w, h = w&^1, h&^1
	return &nv12{w: w, h: h, pix: make([]byte, w*h*3/2)}
}

// parallelPixels is the area from which converting on several cores is worth
// starting goroutines.
const parallelPixels = 256 << 10

// convert updates the part of the picture under r from a BGRA image of the
// same origin: BT.601 limited range, what ffmpeg produces by default for the
// other pipelines.
func (p *nv12) convert(src []byte, stride int, r image.Rectangle) {
	r = image.Rect(r.Min.X&^1, r.Min.Y&^1, (r.Max.X+1)&^1, (r.Max.Y+1)&^1).Intersect(image.Rect(0, 0, p.w, p.h))
	if r.Empty() {
		return
	}
	workers := min(runtime.GOMAXPROCS(0), 4)
	if r.Dx()*r.Dy() < parallelPixels || workers < 2 {
		p.rows(src, stride, r)
		return
	}
	var wg sync.WaitGroup
	band := (r.Dy()/workers + 2) &^ 1
	for y := r.Min.Y; y < r.Max.Y; y += band {
		part := image.Rect(r.Min.X, y, r.Max.X, min(y+band, r.Max.Y))
		wg.Go(func() { p.rows(src, stride, part) })
	}
	wg.Wait()
}

func (p *nv12) rows(src []byte, stride int, r image.Rectangle) {
	n := r.Dx()
	for y := r.Min.Y; y < r.Max.Y; y += 2 {
		s0 := src[y*stride+r.Min.X*4:][:n*4]
		s1 := src[(y+1)*stride+r.Min.X*4:][:n*4]
		y0 := p.pix[y*p.w+r.Min.X:][:n]
		y1 := p.pix[(y+1)*p.w+r.Min.X:][:n]
		uv := p.pix[p.w*p.h+y/2*p.w+r.Min.X:][:n]
		for x := 0; x+1 < n; x += 2 {
			a, b := s0[x*4:x*4+8:x*4+8], s1[x*4:x*4+8:x*4+8]
			b0, g0, r0 := int32(a[0]), int32(a[1]), int32(a[2])
			b1, g1, r1 := int32(a[4]), int32(a[5]), int32(a[6])
			b2, g2, r2 := int32(b[0]), int32(b[1]), int32(b[2])
			b3, g3, r3 := int32(b[4]), int32(b[5]), int32(b[6])
			y0[x] = byte((66*r0 + 129*g0 + 25*b0 + 4224) >> 8)
			y0[x+1] = byte((66*r1 + 129*g1 + 25*b1 + 4224) >> 8)
			y1[x] = byte((66*r2 + 129*g2 + 25*b2 + 4224) >> 8)
			y1[x+1] = byte((66*r3 + 129*g3 + 25*b3 + 4224) >> 8)
			bs, gs, rs := b0+b1+b2+b3, g0+g1+g2+g3, r0+r1+r2+r3
			uv[x] = byte((-38*rs - 74*gs + 112*bs + 131584) >> 10)
			uv[x+1] = byte((112*rs - 94*gs - 18*bs + 131584) >> 10)
		}
	}
}
