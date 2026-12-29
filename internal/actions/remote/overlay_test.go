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

func TestOverlayReportsWhatReallyChanged(t *testing.T) {
	const w, h = 640, 480
	a, b := newCanvas(w, h, 40), newCanvas(w, h, 40)
	o := &overlay{pic: newNV12(w, h), margin: 4}
	o.composed(a.pix, w*4, []image.Rectangle{image.Rect(0, 0, w, h)})
	if c := o.take(true); !c.large || c.tiles != nil || len(c.rects) != 1 {
		t.Fatalf("a whole new picture is %+v", c)
	}
	// Windows reports a line, a scroll bar and a status bar for one
	// character; only the character and a digit differ.
	char, digit := image.Rect(100, 50, 108, 62), image.Rect(500, 470, 506, 478)
	b.fill(char, 200)
	b.fill(digit, 90)
	report := []image.Rectangle{image.Rect(10, 48, 600, 66), image.Rect(610, 0, 630, 460), image.Rect(0, 466, w, h)}
	if !o.composed(b.pix, w*4, report) {
		t.Fatal("the change is not reported")
	}
	c := o.take(true)
	if c.large || len(c.tiles) != 2 || c.tiles[0].at != char || c.tiles[1].at != digit {
		t.Fatalf("changes %v, want %v and %v", c.rects, char, digit)
	}
	if got := c.tiles[0].rgba().Pix[:4]; got[0] != 200 || got[3] != 255 {
		t.Errorf("tile pixel %v", got)
	}
	if o.composed(b.pix, w*4, report) || len(o.take(true).rects) != 0 {
		t.Error("the same image again counts as a change")
	}
	// While tiles are not wanted nothing is compared or cut out.
	o.take(false)
	if !o.composed(b.pix, w*4, report) {
		t.Error("an image is compared although no tiles are wanted")
	}
	if c := o.take(true); !c.large || c.tiles != nil || len(c.rects) != 3 {
		t.Errorf("without tiles: %+v", c)
	}
	// Changes add up until they are taken.
	for i := range 8 {
		b.fill(image.Rect(0, i*50, w, i*50+48), byte(100+i))
		o.composed(b.pix, w*4, []image.Rectangle{image.Rect(0, i*50, w, i*50+48)})
	}
	if c := o.take(true); !c.large || c.tiles != nil || len(c.rects) != 8 {
		t.Errorf("a large change in pieces: large %v, %d tiles, %d rectangles", c.large, len(c.tiles), len(c.rects))
	}
	// A tile cut from an image that is older than a patch shows the patch.
	late := newCanvas(w, h, 40)
	late.fill(char, 250)
	o.add(patch{bgra: cut(late.pix, w*4, image.Point{}, char), seen: 100})
	o.take(true)
	b.fill(image.Rect(90, 50, 100, 62), 10)
	o.composed(b.pix, w*4, []image.Rectangle{image.Rect(90, 48, 120, 66)})
	for _, x := range o.take(true).tiles {
		if in := char.Intersect(x.at); !in.Empty() {
			if got := x.rgba().RGBAAt(in.Min.X-x.at.Min.X, in.Min.Y-x.at.Min.Y); got.R != 250 {
				t.Errorf("a tile undoes the patch: %v", got)
			}
		}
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

func TestLookingAtParts(t *testing.T) {
	const w, h = 1000, 700
	whole := image.Rect(0, 0, w, h)
	all := []image.Rectangle{whole}
	a, b := newCanvas(w, h, 10), newCanvas(w, h, 10)
	char, digit := image.Rect(500, 300, 508, 316), image.Rect(800, 680, 808, 690)
	// A character and its column in the status bar, a key earlier.
	parts := around([]image.Rectangle{char.Add(image.Pt(-8, 0)), digit}, whole)
	area := 0
	for _, p := range parts {
		area += p.Dx() * p.Dy()
	}
	if len(parts) != 2 || !char.In(parts[0]) || !digit.In(parts[1]) || area > w*h/10 {
		t.Fatalf("looking at %v for %v and %v", parts, char, digit)
	}
	b.fill(char, 99)
	b.fill(digit, 99)
	b.fill(image.Rect(0, 100, 50, 108), 99) // elsewhere: for the whole window
	r := changedWithin(a.pix, b.pix, w*4, parts)
	if len(r) != 2 || !char.In(r[0]) || !digit.In(r[1]) || cutOff(r, parts, whole) {
		t.Fatalf("changes %v", r)
	}
	for _, x := range r {
		copyPart(a.pix, b.pix, w*4, x)
	}
	if len(changedWithin(a.pix, b.pix, w*4, parts)) != 0 || len(changedWithin(a.pix, b.pix, w*4, all)) != 1 {
		t.Error("copying the changes does not settle just them")
	}
	// A scrolled page reaches beyond the parts, a line at the window's own
	// edge does not.
	b.fill(image.Rect(100, 0, 900, h), 50)
	if !cutOff(changedWithin(a.pix, b.pix, w*4, parts), parts, whole) {
		t.Error("a change that goes on is taken for complete")
	}
	corner := around([]image.Rectangle{image.Rect(2, 2, 10, 18)}, whole)
	if corner[0].Min != (image.Point{}) || cutOff([]image.Rectangle{image.Rect(0, 0, 10, 18)}, corner, whole) {
		t.Error("the window's edge counts as a cut")
	}
	if cutOff(changedWithin(a.pix, b.pix, w*4, all), all, whole) {
		t.Error("the whole window cuts something off")
	}
	if r := around([]image.Rectangle{image.Rect(0, 0, 900, 600)}, whole); r != nil {
		t.Errorf("after a large change %v is looked at", r)
	}
}
