package remote

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/png"
	"testing"
	"testing/synctest"
	"time"
)

type fakeChannel struct {
	msgs    [][]byte
	backlog uint64
}

func (c *fakeChannel) Send(b []byte) error {
	c.msgs = append(c.msgs, bytes.Clone(b))
	return nil
}
func (c *fakeChannel) BufferedAmount() uint64 { return c.backlog }

func someTile(at image.Rectangle) tile {
	c := newCanvas(at.Max.X, at.Max.Y, 77)
	return cut(c.pix, c.w*4, image.Point{}, at)
}

func TestTileMessages(t *testing.T) {
	c := &fakeChannel{}
	reachable := false
	all := func() []tileChannel { return []tileChannel{c} }
	s := &tileSender{to: func() ([]tileChannel, bool) { return all(), reachable }, all: all}
	at := image.Rect(20, 30, 36, 46)
	if s.send([]tile{someTile(at)}) {
		t.Fatal("sent although someone needs the video")
	}
	reachable = true
	s.reset()
	if len(c.msgs) != 0 {
		t.Error("nothing was sent, nothing needs removing")
	}
	if !s.send([]tile{someTile(at), someTile(at.Add(image.Pt(50, 0)))}) || len(c.msgs) != 2 {
		t.Fatalf("%d messages", len(c.msgs))
	}
	m := c.msgs[1]
	if m[0] != tileDraw || binary.BigEndian.Uint32(m[1:]) != 1 || binary.BigEndian.Uint16(m[5:]) != 70 || binary.BigEndian.Uint16(m[7:]) != 30 ||
		binary.BigEndian.Uint16(m[9:]) != 16 || binary.BigEndian.Uint16(m[11:]) != 16 {
		t.Errorf("header %v", m[:13])
	}
	img, err := png.Decode(bytes.NewReader(m[13:]))
	if err != nil || img.Bounds() != image.Rect(0, 0, 16, 16) {
		t.Fatalf("image: %v", err)
	}
	if r, _, _, a := img.At(3, 3).RGBA(); r>>8 != 77 || a>>8 != 255 {
		t.Errorf("pixel %d alpha %d", r>>8, a>>8)
	}
	s.clear(tileClear{before: 2, rects: []image.Rectangle{at}}, 0xfffffff0)
	m = c.msgs[2]
	if m[0] != tileErase || binary.BigEndian.Uint32(m[1:]) != 2 || binary.BigEndian.Uint32(m[5:]) != 0xfffffff0 || m[9] != 0 || len(m) != 18 {
		t.Errorf("erase %v", m)
	}
	s.clear(tileClear{}, 1)
	s.clear(tileClear{before: 2, rects: []image.Rectangle{at}}, 2)
	if len(c.msgs) != 3 {
		t.Error("a frame that replaces no tile sends a message")
	}
	// The other tile is still there; one drawn after the frame was made
	// outlives the frame.
	other := at.Add(image.Pt(50, 0))
	s.send([]tile{someTile(other)})
	touch := []image.Rectangle{image.Rect(0, 0, other.Min.X+3, 500)} // only its edge
	s.clear(tileClear{before: 2, rects: touch}, 3)
	s.clear(tileClear{before: 3, rects: touch}, 4)
	s.clear(tileClear{before: 3, rects: touch}, 5)
	if len(c.msgs) != 5 {
		t.Fatalf("%d messages, want a tile and one removal more", len(c.msgs)-3)
	}
	if m := c.msgs[4]; binary.BigEndian.Uint32(m[5:]) != 4 || len(m) != 18 || int(binary.BigEndian.Uint16(m[10:])) != other.Min.X || binary.BigEndian.Uint16(m[14:]) != 16 {
		t.Errorf("a touched tile is not removed as a whole: %v", m)
	}

	// With everyone waiting for a keyframe nothing has to be sent, but the
	// numbers go on.
	n, msgs := s.next(), len(c.msgs)
	s.to = func() ([]tileChannel, bool) { return nil, true }
	if !s.send([]tile{someTile(at)}) || s.next() != n+1 || len(c.msgs) != msgs {
		t.Error("tiles without anyone to send them to")
	}
	s.eraseFor(c, 5, 77)
	if m := c.msgs[len(c.msgs)-1]; m[0] != tileErase || binary.BigEndian.Uint32(m[1:]) != 5 || binary.BigEndian.Uint16(m[14:]) != 0xffff {
		t.Errorf("erase for one viewer: %v", m)
	}
	var none *tileSender
	none.reset()
	none.clear(tileClear{before: 1, rects: []image.Rectangle{at}}, 1)
	if none.send([]tile{someTile(at)}) || none.next() != 0 {
		t.Error("a nil sender sends")
	}
}

// typingGrabber changes a character every period, and everything at big.
type typingGrabber struct {
	scriptedGrabber
	big   time.Time
	first bool
	seen  bool
}

func (g *typingGrabber) Take(bool) change {
	at := image.Rect(8, 8, 16, 20)
	switch {
	case !g.first:
		g.first = true
		return change{large: true, rects: []image.Rectangle{image.Rect(0, 0, 64, 64)}}
	case !g.seen && !time.Now().Before(g.big):
		g.seen = true
		return change{large: true, rects: []image.Rectangle{image.Rect(0, 0, 64, 32)}}
	}
	return change{rects: []image.Rectangle{at}, tiles: []tile{someTile(at)}}
}

func TestPumpSendsSmallChangesAsTiles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &fakeChannel{}
		all := func() []tileChannel { return []tileChannel{c} }
		s := &tileSender{to: func() ([]tileChannel, bool) { return all(), true }, all: all}
		p := newPump(Params{FPS: 30, tiles: s})
		start := time.Now()
		g := &typingGrabber{scriptedGrabber: scriptedGrabber{stillPicture: stillPicture{newNV12(64, 64)}, period: 125 * time.Millisecond, next: start, stop: start.Add(10 * time.Second)},
			big: start.Add(4900 * time.Millisecond)}
		e := &encoderPipe{p: p, start: start, delay: 10 * time.Millisecond}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		if err := p.run(ctx, g, e); err != nil {
			t.Fatal(err)
		}
		// 80 changes: two large ones as video, with the repeats that settle
		// them, the others as tiles.
		var tiles, erasures int
		for i, m := range c.msgs {
			if m[0] == tileDraw {
				tiles++
				continue
			}
			erasures++
			if before := binary.BigEndian.Uint32(m[1:]); int(before) != tiles {
				t.Errorf("message %d removes tiles before %d, %d were sent", i, before, tiles)
			}
			// It names the frame that was written for the large change.
			if n := int(binary.BigEndian.Uint32(m[5:])); n < 1 || n > len(e.frames) || e.frames[n-1].at < 4900*time.Millisecond || e.frames[n-1].at > 5100*time.Millisecond {
				t.Errorf("tiles are removed with frame %d", n)
			}
		}
		if tiles < 76 || erasures != 1 {
			t.Errorf("%d tiles, %d erasures", tiles, erasures)
		}
		if n := len(e.frames); n > 45 {
			t.Errorf("%d video frames for two large changes", n)
		}
	})
}

func TestTileBudget(t *testing.T) {
	now := time.Unix(1000, 0)
	at := func(rects ...image.Rectangle) change {
		c := change{rects: rects}
		for _, r := range rects {
			c.tiles = append(c.tiles, tile{at: r})
		}
		return c
	}
	var b tileBudget
	// Fast typing: a character, the caret, a position in the status bar.
	key := at(image.Rect(0, 0, 20, 20), image.Rect(20, 0, 22, 20), image.Rect(500, 700, 520, 710))
	for i := range 600 {
		if !b.allow(key, now) {
			t.Fatalf("key %d goes by the video", i)
		}
		now = now.Add(25 * time.Millisecond) // twice for each of 20 keys a second
	}
	// A dragged window: strips along its edges, 50 times a second. Once it
	// counts as moving its changes come without tiles.
	strips := at(image.Rect(0, 0, 1400, 6), image.Rect(0, 700, 1400, 706), image.Rect(0, 0, 6, 700), image.Rect(1400, 0, 1406, 700))
	video := 0
	for range 100 {
		c := strips
		if b.moving(now) {
			c = change{rects: strips.rects, large: true}
		}
		if !b.allow(c, now) {
			video++
		}
		now = now.Add(20 * time.Millisecond)
	}
	if video < 80 || !b.moving(now) {
		t.Errorf("only %d of 100 steps of a drag go by the video", video)
	}
	// Small changes do not prolong the motion.
	for range 20 {
		b.allow(key, now)
		now = now.Add(20 * time.Millisecond)
	}
	if b.moving(now) || !b.allow(key, now) {
		t.Error("tiles are not used again after the motion")
	}
	if c := at(make([]image.Rectangle, maxTiles+1)...); b.allow(c, now) {
		t.Error("a change in many pieces goes as tiles")
	}
	// A single large change is not a motion.
	b = tileBudget{}
	if b.allow(change{large: true, rects: []image.Rectangle{image.Rect(0, 0, 1000, 1000)}}, now) || b.moving(now) || !b.allow(key, now) {
		t.Error("after one large change typing goes by the video")
	}
}
