package remote

import (
	"bytes"
	"image"
	"math/rand"
	"testing"
)

// canvas is a BGRA image to paint on.
type canvas struct {
	pix  []byte
	w, h int
}

func newCanvas(w, h int, shade byte) *canvas {
	c := &canvas{make([]byte, w*h*4), w, h}
	c.fill(image.Rect(0, 0, w, h), shade)
	return c
}

func (c *canvas) fill(r image.Rectangle, shade byte) {
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			copy(c.pix[(y*c.w+x)*4:], []byte{shade, shade, shade, 255})
		}
	}
}

func (c *canvas) nv12() []byte {
	p := newNV12(c.w, c.h)
	p.convert(c.pix, c.w*4, image.Rect(0, 0, c.w, c.h))
	return p.pix
}

func TestOverlayOrdersEarlyAndComposedImages(t *testing.T) {
	const w, h = 64, 32
	all, spot := image.Rect(0, 0, w, h), image.Rect(20, 10, 36, 20)
	before, after := newCanvas(w, h, 40), newCanvas(w, h, 40)
	after.fill(spot, 200)
	setup := func() *overlay {
		o := &overlay{pic: newNV12(w, h), margin: 4}
		o.composed(before.pix, w*4, []image.Rectangle{all})
		// The window's own content already has the change, at time 100.
		o.add(patch{bgra: cut(after.pix, w*4, image.Point{}, spot), seen: 100})
		if !bytes.Equal(o.pic.pix, after.nv12()) {
			t.Fatal("the patch is not shown at once")
		}
		return o
	}

	// An image composed before the change arrives late: it must not undo it.
	o := setup()
	if r := o.settle(97); r != nil {
		t.Errorf("an older image settles %v", r)
	}
	o.composed(before.pix, w*4, []image.Rectangle{image.Rect(0, 8, w, 24)})
	if !bytes.Equal(o.pic.pix, after.nv12()) {
		t.Error("an older image undid the change")
	}
	// Nor one composed so shortly after that it may lack it.
	if r := o.settle(103); r != nil {
		t.Errorf("an image within the margin settles %v", r)
	}

	// The next one replaces the patch even where it reports no change:
	// what was read may never have been visible.
	r := o.settle(130)
	if len(r) != 1 || r[0] != spot {
		t.Fatalf("settle = %v, want %v", r, spot)
	}
	o.composed(before.pix, w*4, r)
	if !bytes.Equal(o.pic.pix, before.nv12()) {
		t.Error("a wrong patch outlived the desktop's image")
	}
	if o.oldest() != 0 {
		t.Error("a settled patch is still kept")
	}

	// An image that confirms the patch leaves the picture as it is.
	o = setup()
	if o.composed(after.pix, w*4, o.settle(130)) {
		t.Error("confirming a patch counts as a change")
	}
	if !bytes.Equal(o.pic.pix, after.nv12()) || !o.composed(before.pix, w*4, []image.Rectangle{spot}) {
		t.Error("a real change is not reported")
	}

	// Of two patches the later one wins, also when both are applied again.
	o = setup()
	third := newCanvas(w, h, 40)
	third.fill(spot, 200)
	third.fill(image.Rect(28, 10, 44, 20), 120)
	o.add(patch{bgra: cut(third.pix, w*4, image.Point{}, image.Rect(28, 10, 44, 20)), seen: 120})
	o.composed(before.pix, w*4, []image.Rectangle{all})
	if !bytes.Equal(o.pic.pix, third.nv12()) {
		t.Error("patches are applied in the wrong order")
	}
}

func TestPatchAtOddPosition(t *testing.T) {
	const w, h = 40, 40
	c := newCanvas(w, h, 0)
	for i := range c.pix {
		c.pix[i] = byte(i * 7)
	}
	o := &overlay{pic: newNV12(w, h)}
	o.add(patch{bgra: cut(c.pix, w*4, image.Point{}, image.Rect(5, 7, 32, 29))})
	want := newNV12(w, h)
	want.convert(c.pix, w*4, image.Rect(6, 8, 32, 28))
	if !bytes.Equal(o.pic.pix, want.pix) {
		t.Error("a patch on odd coordinates is converted wrongly")
	}
}

func TestChangedRects(t *testing.T) {
	const w, h = 300, 200
	a, b := newCanvas(w, h, 10), newCanvas(w, h, 10)
	if r := changedRects(a.pix, b.pix, w*4, w, h); r != nil {
		t.Errorf("equal images differ at %v", r)
	}
	char, status := image.Rect(100, 50, 108, 62), image.Rect(200, 180, 240, 190)
	b.fill(char, 99)
	b.fill(status, 99)
	r := changedRects(a.pix, b.pix, w*4, w, h)
	if len(r) != 2 || !char.In(r[0]) || !status.In(r[1]) {
		t.Fatalf("changes at %v, want around %v and %v", r, char, status)
	}
	if r[0].Dx() > 8+2*compareStep/4 || r[0].Dy() != char.Dy() {
		t.Errorf("%v is much more than %v", r[0], char)
	}
	// Whatever changes is covered, in at most maxChanges rectangles.
	rnd := rand.New(rand.NewSource(3))
	for range 200 {
		b := &canvas{bytes.Clone(a.pix), w, h}
		for range rnd.Intn(20) {
			x, y := rnd.Intn(w-1), rnd.Intn(h-1)
			b.fill(image.Rect(x, y, min(x+1+rnd.Intn(30), w), min(y+1+rnd.Intn(4), h)), byte(rnd.Intn(256)))
		}
		rects := changedRects(a.pix, b.pix, w*4, w, h)
		if len(rects) > maxChanges {
			t.Fatalf("%d rectangles", len(rects))
		}
		patched := &canvas{bytes.Clone(a.pix), w, h}
		for _, r := range rects {
			c := cut(b.pix, w*4, image.Point{}, r)
			for y := range r.Dy() {
				copy(patched.pix[((r.Min.Y+y)*w+r.Min.X)*4:], c.pix[y*c.stride:][:c.stride])
			}
		}
		if !bytes.Equal(patched.pix, b.pix) {
			t.Fatalf("%v do not cover the change", rects)
		}
	}
}

func TestMergeRects(t *testing.T) {
	got := mergeRects([]image.Rectangle{image.Rect(0, 0, 10, 10), image.Rect(50, 50, 60, 60)},
		[]image.Rectangle{image.Rect(5, 5, 55, 55), image.Rect(80, 0, 90, 10)})
	if len(got) != 2 || got[0] != image.Rect(0, 0, 60, 60) || got[1] != image.Rect(80, 0, 90, 10) {
		t.Errorf("merged = %v", got)
	}
}
