package remote

import (
	"bytes"
	"image"
	"slices"
)

// A patch is a piece of a window's content that was read from the window
// itself, before the compositor put it on the desktop.
type patch struct {
	bgra
	// seen is when it was read, on the clock of the compositor's times.
	seen int64
}

// overlay keeps a picture consistent that is fed from two sides: composed
// desktop images, which are right but late, and patches, which are early.
// An image composed before a patch was seen must not undo it, and the first
// one composed after it replaces it, whether the patch was right or not.
type overlay struct {
	pic     *nv12
	patches []patch
	// margin is how much later than a patch an image has to be composed to
	// be sure to contain what the patch shows.
	margin int64
	before []byte // scratch of composed
	out    change // since the last take
	whole  bool   // changes are for the video, whatever their size
}

// A tile is a piece of the picture as it is, to be shown over the video.
type tile = bgra

// change is what happened to the picture.
type change struct {
	// rects are the parts that changed.
	rects []image.Rectangle
	// tiles are their contents, unless large is set.
	tiles []tile
	// large changes are for the video.
	large bool
}

// maxTileArea is how many pixels may change at once for the change to be
// sent as tiles. The encoder works on the whole picture whatever changed:
// about 10 ms of CPU for 1920x1080, against less than one for a line of
// text as a tile.
const maxTileArea = 128 << 10

// note records a change; without pix it is one for the video.
func (o *overlay) note(r image.Rectangle, t *tile) {
	area := r.Dx() * r.Dy()
	for _, x := range o.out.tiles {
		area += x.at.Dx() * x.at.Dy()
	}
	o.out.rects = append(o.out.rects, r)
	if t == nil || area > maxTileArea {
		o.out.large, o.out.tiles = true, nil
	}
	if !o.out.large {
		o.out.tiles = append(o.out.tiles, *t)
	}
}

// take returns what changed since it was called last, and sets whether the
// next changes are worth comparing and cutting out.
func (o *overlay) take(tiles bool) change {
	c := o.out
	o.out, o.whole = change{}, !tiles
	return c
}

// add applies patches.
func (o *overlay) add(ps ...patch) {
	for _, p := range ps {
		o.pic.convertFrom(p.bgra, p.at)
		o.note(p.at, &p.bgra)
	}
	o.patches = append(o.patches, ps...)
}

// settle drops the patches that an image composed at that time replaces and
// returns where they were: that part of the image is wanted too.
func (o *overlay) settle(composed int64) []image.Rectangle {
	var out []image.Rectangle
	keep := o.patches[:0]
	for _, p := range o.patches {
		if composed > p.seen+o.margin {
			out = append(out, p.at)
		} else {
			keep = append(keep, p)
		}
	}
	clear(o.patches[len(keep):])
	o.patches = keep
	return out
}

// composed applies the changed parts of a desktop image, below the patches
// that are newer than it. It reports whether the picture is different now:
// Windows reports more than what changed, and an image that only confirms a
// patch is not worth sending.
func (o *overlay) composed(pix []byte, stride int, dirty []image.Rectangle) bool {
	dirty = mergeRects(nil, dirty)
	area := 0
	for _, r := range dirty {
		area += r.Dx() * r.Dy()
	}
	small := area <= maxTileArea && !o.whole
	o.before = o.before[:0]
	if small {
		for _, r := range dirty {
			o.before = o.pic.copyOf(o.before, r)
		}
	}
	for _, r := range dirty {
		o.pic.convert(pix, stride, r)
	}
	for _, p := range o.patches {
		for _, r := range dirty {
			if r.Inset(-2).Overlaps(p.at) { // conversion rounds outwards
				o.pic.convertFrom(p.bgra, p.at)
				break
			}
		}
	}
	if !small {
		for _, r := range dirty {
			o.note(r, nil)
		}
		return true
	}
	different := false
	rest := o.before
	for _, r := range dirty {
		var box image.Rectangle
		if box, rest = o.pic.changed(rest, r); box.Empty() {
			continue
		}
		different = true
		t := cut(pix, stride, image.Point{}, box)
		for _, p := range o.patches {
			t.paint(p.bgra)
		}
		o.note(box, &t)
	}
	return different
}

// paint puts src where it covers b.
func (b *bgra) paint(src bgra) {
	r := b.at.Intersect(src.at)
	for y := r.Min.Y; y < r.Max.Y; y++ {
		copy(b.pix[(y-b.at.Min.Y)*b.stride+(r.Min.X-b.at.Min.X)*4:][:r.Dx()*4], src.pix[(y-src.at.Min.Y)*src.stride+(r.Min.X-src.at.Min.X)*4:])
	}
}

// oldest is when the oldest patch was seen, 0 without one.
func (o *overlay) oldest() int64 {
	if len(o.patches) == 0 {
		return 0
	}
	return o.patches[0].seen
}

// Limits of changedRects.
const (
	mergeRows   = 12 // changed rows this close belong together
	maxChanges  = 8
	compareStep = 64 // bytes
)

// changedRects lists where two images of the same size differ, as a few
// rectangles from top to bottom.
func changedRects(a, b []byte, stride, w, h int) []image.Rectangle {
	var out []image.Rectangle
	for y := 0; y < h; y++ {
		ra, rb := a[y*stride:][:w*4], b[y*stride:][:w*4]
		if bytes.Equal(ra, rb) {
			continue
		}
		lo, hi := 0, len(ra)
		for lo+compareStep < hi && bytes.Equal(ra[lo:lo+compareStep], rb[lo:lo+compareStep]) {
			lo += compareStep
		}
		for hi-compareStep > lo && bytes.Equal(ra[hi-compareStep:hi], rb[hi-compareStep:hi]) {
			hi -= compareStep
		}
		r := image.Rect(lo/4, y, (hi+3)/4, y+1)
		if n := len(out); n > 0 && (y-out[n-1].Max.Y < mergeRows || n == maxChanges) {
			out[n-1] = out[n-1].Union(r)
		} else {
			out = append(out, r)
		}
	}
	return out
}

// changedWithin is changedRects for parts of the images.
func changedWithin(a, b []byte, stride int, parts []image.Rectangle) []image.Rectangle {
	var out []image.Rectangle
	for _, r := range parts {
		at := r.Min.Y*stride + r.Min.X*4
		for _, c := range changedRects(a[at:], b[at:], stride, r.Dx(), r.Dy()) {
			out = append(out, c.Add(r.Min))
		}
	}
	return out
}

// copyPart copies the part r from one image to another of the same size.
func copyPart(dst, src []byte, stride int, r image.Rectangle) {
	for y := r.Min.Y; y < r.Max.Y; y++ {
		at := y*stride + r.Min.X*4
		copy(dst[at:at+r.Dx()*4], src[at:])
	}
}

// around lists where the next changes are to be expected after these: typing
// goes on next to the last character, and a position in a status bar changes
// again where it is. It is empty if they are too many or too large to tell.
func around(rects []image.Rectangle, whole image.Rectangle) []image.Rectangle {
	var out []image.Rectangle
	for _, r := range rects {
		if r.Dx() > 400 || r.Dy() > 80 {
			return nil
		}
		out = mergeRects(out, []image.Rectangle{image.Rect(r.Min.X-120, r.Min.Y-30, r.Max.X+120, r.Max.Y+30).Intersect(whole)})
	}
	if len(out) > 3 {
		return nil
	}
	return out
}

// cutOff reports whether a change found within parts may go on beyond them.
func cutOff(rects, parts []image.Rectangle, whole image.Rectangle) bool {
	for _, r := range rects {
		i := slices.IndexFunc(parts, r.In)
		if i < 0 {
			return true
		}
		part := parts[i]
		if r.Min.X <= part.Min.X && part.Min.X > whole.Min.X || r.Min.Y <= part.Min.Y && part.Min.Y > whole.Min.Y ||
			r.Max.X >= part.Max.X && part.Max.X < whole.Max.X || r.Max.Y >= part.Max.Y && part.Max.Y < whole.Max.Y {
			return true
		}
	}
	return false
}

// mergeRects adds more to rects, uniting what overlaps.
func mergeRects(rects, more []image.Rectangle) []image.Rectangle {
	for _, r := range more {
		for i := 0; i < len(rects); {
			if r.Overlaps(rects[i]) {
				r = r.Union(rects[i])
				rects = append(rects[:i], rects[i+1:]...)
				i = 0
				continue
			}
			i++
		}
		rects = append(rects, r)
	}
	return rects
}

// cut copies the part r of an image whose top left pixel is at origin.
func cut(pix []byte, stride int, origin image.Point, r image.Rectangle) bgra {
	out := bgra{pix: make([]byte, r.Dx()*4*r.Dy()), stride: r.Dx() * 4, at: r}
	for y := 0; y < r.Dy(); y++ {
		copy(out.pix[y*out.stride:][:out.stride], pix[(r.Min.Y-origin.Y+y)*stride+(r.Min.X-origin.X)*4:])
	}
	return out
}
