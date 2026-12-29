package remote

import (
	"bytes"
	"image"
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
}

// add applies patches.
func (o *overlay) add(ps ...patch) {
	for _, p := range ps {
		o.pic.convertFrom(p.bgra, p.at)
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
// an image that only confirms a patch is not worth another frame.
func (o *overlay) composed(pix []byte, stride int, dirty []image.Rectangle) bool {
	var touched image.Rectangle
	for _, r := range dirty {
		touched = touched.Union(r)
	}
	// Comparing pays for the small changes that typing makes; a large one
	// is hardly ever the same.
	small := touched.Dx()*touched.Dy() < parallelPixels
	if small {
		// Patches applied again below lie partly outside.
		for _, p := range o.patches {
			touched = touched.Union(p.at)
		}
		o.before = o.pic.copyOf(o.before[:0], touched)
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
	return !small || !o.pic.equals(o.before, touched)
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
