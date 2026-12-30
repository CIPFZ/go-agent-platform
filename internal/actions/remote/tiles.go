package remote

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/png"
	"slices"
	"sync"
	"time"
)

// Small changes, such as a typed character, bypass the encoder: they are
// sent as lossless images on a data channel and drawn on a canvas over the
// video. A large change goes by the video. The tiles under it are removed at
// the moment the page shows the video frame that contains it, known by its
// RTP timestamp.
//
// Messages, big endian:
//
//	1, seq u32, x y w h u16, PNG: draw a tile
//	2, before u32, timestamp u32, now u8, (x y w h u16)*: once a frame with
//	   this timestamp or a later one is shown (or at once, if now is 1),
//	   remove the tiles with a smaller seq there
const (
	tileDraw  = 1
	tileErase = 2

	// maxTileBytes is how much a change may take as tiles. More is better
	// off as video.
	maxTileBytes = 48 << 10
	// maxTileBacklog is how much may wait in the channel.
	maxTileBacklog = 128 << 10
)

// tileChannel is the part of a data channel a tileSender uses.
type tileChannel interface {
	Send(data []byte) error
	BufferedAmount() uint64
}

// tileClear says which tiles a video frame replaces: those before a number,
// within rects.
type tileClear struct {
	before uint32
	rects  []image.Rectangle
}

func (c *tileClear) add(d tileClear) {
	c.before = max(c.before, d.before)
	c.rects = append(c.rects[:len(c.rects):len(c.rects)], d.rects...)
}

// tileSender sends tiles to the viewers. A nil one sends nothing.
type tileSender struct {
	// to lists who tiles are sent to; ok is false if some viewer needs the
	// video. all also has those who miss them at the moment.
	to  func() (chs []tileChannel, ok bool)
	all func() []tileChannel

	mu  sync.Mutex
	seq uint32 // of the next tile
	// shown is where viewers have tiles, each with the last tile's number.
	// Moving content makes large changes many times a second, mostly where
	// no tile is: those need no message.
	shown []shownTile
}

type shownTile struct {
	seq uint32
	at  image.Rectangle
}

// maxShown bounds the list; beyond it, neighbours are taken together.
const maxShown = 64

func (t *tileSender) show(seq uint32, r image.Rectangle) {
	for i := range t.shown {
		if s := &t.shown[i]; r.In(s.at) || s.at.In(r) || i == maxShown-1 {
			s.seq, s.at = seq, s.at.Union(r)
			return
		}
	}
	t.shown = append(t.shown, shownTile{seq, r})
}

// hide forgets the tiles that c touches and returns where they are. They are
// removed as a whole: the frame has the whole picture.
func (t *tileSender) hide(c tileClear) (gone []image.Rectangle) {
	t.shown = slices.DeleteFunc(t.shown, func(s shownTile) bool {
		if s.seq >= c.before || !slices.ContainsFunc(c.rects, s.at.Overlaps) {
			return false
		}
		gone = append(gone, s.at)
		return true
	})
	return gone
}

// next is the number of the next tile.
func (t *tileSender) next() uint32 {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.seq
}

// pngBuffers lets PNG encoders share their large state.
type pngBuffers struct{ p sync.Pool }

func (b *pngBuffers) Get() *png.EncoderBuffer {
	e, _ := b.p.Get().(*png.EncoderBuffer)
	return e
}
func (b *pngBuffers) Put(e *png.EncoderBuffer) { b.p.Put(e) }

var tileEncoder = png.Encoder{CompressionLevel: png.BestSpeed, BufferPool: &pngBuffers{}}

func putRect(b []byte, r image.Rectangle) []byte {
	for _, v := range [...]int{r.Min.X, r.Min.Y, r.Dx(), r.Dy()} {
		b = binary.BigEndian.AppendUint16(b, uint16(v))
	}
	return b
}

// send sends tiles, all or none. It reports false when they have to go by
// the video.
func (t *tileSender) send(tiles []tile) bool {
	if t == nil || len(tiles) == 0 {
		return false
	}
	chs, ok := t.to()
	if !ok {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	msgs, size := make([][]byte, 0, len(tiles)), 0
	for i, x := range tiles {
		if len(chs) == 0 {
			break // everyone waits for a keyframe, which will have it
		}
		var b bytes.Buffer
		b.WriteByte(tileDraw)
		b.Write(putRect(binary.BigEndian.AppendUint32(nil, t.seq+uint32(i)), x.at))
		if tileEncoder.Encode(&b, x.rgba()) != nil {
			return false
		}
		if size += b.Len(); size > maxTileBytes {
			return false
		}
		msgs = append(msgs, b.Bytes())
	}
	for _, m := range msgs {
		for _, ch := range chs {
			_ = ch.Send(m) // fails only if the viewer is going
		}
	}
	for _, x := range tiles {
		t.show(t.seq, x.at)
		t.seq++
	}
	return true
}

// clear tells the viewers which tiles the frame with this timestamp
// replaces.
func (t *tileSender) clear(c tileClear, timestamp uint32) {
	if len(c.rects) > 0 {
		t.erase(c, timestamp, false)
	}
}

var everywhere = []image.Rectangle{image.Rect(0, 0, 0xffff, 0xffff)}

// reset removes all tiles at once.
func (t *tileSender) reset() {
	t.erase(tileClear{before: t.next(), rects: []image.Rectangle{image.Rect(0, 0, 1<<16, 1<<16)}}, 0, true)
}

func (t *tileSender) erase(c tileClear, timestamp uint32, now bool) {
	if t == nil {
		return
	}
	t.mu.Lock()
	gone := t.hide(c)
	t.mu.Unlock()
	if len(gone) == 0 {
		return
	}
	msg := eraseMessage(c.before, timestamp, now, gone)
	for _, ch := range t.all() {
		_ = ch.Send(msg)
	}
}

// eraseFor removes the tiles one viewer has, with a frame that has them all.
func (t *tileSender) eraseFor(ch tileChannel, before, timestamp uint32) {
	if ch != nil && before > 0 {
		_ = ch.Send(eraseMessage(before, timestamp, false, everywhere))
	}
}

func eraseMessage(before, timestamp uint32, now bool, rects []image.Rectangle) []byte {
	b := binary.BigEndian.AppendUint32([]byte{tileErase}, before)
	b = append(binary.BigEndian.AppendUint32(b, timestamp), 0)
	if now {
		b[len(b)-1] = 1
	}
	for _, r := range rects {
		b = putRect(b, r)
	}
	return b
}

// tileBudget keeps tiles to what they are good for. Single small changes cost
// a fraction of a video frame; a window that is dragged also changes little
// at a time, but constantly and in many strips, which the encoder does
// better.
type tileBudget struct {
	left  float64
	at    time.Time
	video time.Time // until when everything goes by the video
}

const (
	budgetMost      = 256 << 10 // pixels
	budgetPerSecond = 768 << 10
	pixelsPerTile   = 1 << 10 // what a tile costs besides its area
	maxTiles        = 12      // for one change
	smallChange     = 16 << 10
	// motionPause is how long no more than small changes may happen until
	// tiles are used again.
	motionPause = 300 * time.Millisecond
)

// moving reports whether tiles are not even worth preparing.
func (b *tileBudget) moving(now time.Time) bool { return now.Before(b.video) }

// allow decides about a change and accounts for it.
func (b *tileBudget) allow(c change, now time.Time) bool {
	cost := 0
	for _, r := range c.rects {
		cost += r.Dx()*r.Dy() + pixelsPerTile
	}
	if b.at.IsZero() {
		b.left = budgetMost
	} else {
		b.left = min(b.left+now.Sub(b.at).Seconds()*budgetPerSecond, budgetMost)
	}
	b.at = now
	switch {
	case b.moving(now):
		if cost > smallChange {
			b.video = now.Add(motionPause)
		}
		return false
	case c.large:
		return false
	case len(c.tiles) > maxTiles || float64(cost) > b.left:
		b.video = now.Add(motionPause)
		return false
	}
	b.left -= float64(cost)
	return true
}

// rgba is the tile as an opaque image.
func (b *bgra) rgba() *image.RGBA {
	m := image.NewRGBA(image.Rect(0, 0, b.at.Dx(), b.at.Dy()))
	for y := range b.at.Dy() {
		src, dst := b.pix[y*b.stride:][:b.at.Dx()*4], m.Pix[y*m.Stride:]
		for x := 0; x < len(src); x += 4 {
			dst[x], dst[x+1], dst[x+2], dst[x+3] = src[x+2], src[x+1], src[x], 255
		}
	}
	return m
}
