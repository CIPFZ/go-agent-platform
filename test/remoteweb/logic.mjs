// Fast geometry and viewing-policy checks; no browser or network required.
// These exercise the page's functions with explicit DOM measurements. Actual
// browser layout and media playback are checked separately by check.mjs.
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';

const html = readFileSync(new URL('../../internal/actions/remote/web/index.html', import.meta.url), 'utf8');
const script = html.match(/<script>([\s\S]*?)<\/script>/)[1];
new vm.Script(script); // Check the whole page for syntax errors as well.
const functions = script.match(/^function (?:layoutPicture|picture|remotePoint|reportViewing|teardown)\([^]*?^}/gm);
assert.equal(functions.length, 5);
const fit = { value: 'sharp' }, sent = [], cleared = [];
const stage = {
  clientWidth: 1440, clientHeight: 964, scrollLeft: 0, scrollTop: 0,
  getBoundingClientRect: () => ({ left: 0, top: 36 }),
};
const video = {
  videoWidth: 2560, videoHeight: 1600, paused: false, readyState: 4, style: {},
  getBoundingClientRect() {
    return { width: parseFloat(this.style.width), height: parseFloat(this.style.height),
      left: parseFloat(this.style.marginLeft) - stage.scrollLeft,
      top: 36 + parseFloat(this.style.marginTop) - stage.scrollTop };
  },
};
const tileCanvas = { style: {}, width: 0, height: 0 };
const ctx = vm.createContext({
  tileCanvas, resetTiles() {},
  $: () => fit, stage, video, window: { devicePixelRatio: 2 },
  document: { visibilityState: 'visible' }, applyCursor() {},
  session: { display: { x: -100, y: 50, w: 2560, h: 1600 } },
  chControl: { readyState: 'open', send: text => sent.push(JSON.parse(text)) },
  statsTimer: 10, viewingTimer: 11, clearInterval: id => cleared.push(id),
  pc: null, chInput: null, chPointer: null, chTiles: null, down: new Set(), lastStats: null,
});
vm.runInContext(functions.join('\n'), ctx);
const near = (actual, expected) => assert.ok(Math.abs(actual - expected) < 0.01, `${actual} != ${expected}`);
for (const dpr of [1, 1.25, 1.5, 2, 3]) {
  ctx.window.devicePixelRatio = dpr;
  for (const [width, height] of [[1440, 964], [900, 614]]) {
    stage.clientWidth = width; stage.clientHeight = height;
    for (const mode of ['sharp', 'fit', 'pixel']) {
      fit.value = mode; ctx.layoutPicture();
      const rect = video.getBoundingClientRect();
      if (mode === 'pixel') { near(rect.width * dpr, 2560); near(rect.height * dpr, 1600); }
      else {
        assert.ok(rect.width <= width + 0.01 && rect.height <= height + 0.01, 'picture fits viewport');
        if (mode === 'sharp') assert.ok(rect.width * dpr <= 2560 + 0.01, 'sharp mode never enlarges');
        if (mode === 'fit') assert.ok(Math.abs(rect.width - width) < 0.01 || Math.abs(rect.height - height) < 0.01, 'fit fills one axis');
      }
      near(rect.width / rect.height, 1.6);
      assert.deepEqual([tileCanvas.width, tileCanvas.height, tileCanvas.style.width, tileCanvas.style.left, tileCanvas.style.top],
        [2560, 1600, video.style.width, video.style.marginLeft, video.style.marginTop], 'tiles lie on the picture');
      near(rect.left * dpr, Math.round(rect.left * dpr));
      near(rect.top * dpr, Math.round(rect.top * dpr));
      const point = ctx.remotePoint({ clientX: rect.left + rect.width / 4, clientY: rect.top + rect.height / 4 });
      assert.equal(point.x, 540); assert.equal(point.y, 450);
    }
  }
}
// An explicit high-DPI regression: native 2560x1600 must occupy 1280x800
// CSS pixels on a DPR-2 browser, not 2560x1600 CSS pixels.
ctx.window.devicePixelRatio = 2;
stage.clientWidth = 1440; stage.clientHeight = 964; fit.value = 'sharp'; ctx.layoutPicture();
near(video.getBoundingClientRect().width, 1280); near(video.getBoundingClientRect().height, 800);
fit.value = 'pixel'; ctx.layoutPicture(); stage.scrollLeft = 200; stage.scrollTop = 100;
let rect = video.getBoundingClientRect();
let point = ctx.remotePoint({ clientX: rect.left + 250, clientY: rect.top + 200 });
assert.equal(point.x, 400); assert.equal(point.y, 450);
point = ctx.remotePoint({ clientX: rect.left - 20, clientY: rect.top + rect.height + 20 });
assert.equal(point.x, -100); assert.equal(point.y, 1649);

function viewingCount() { sent.length = 0; ctx.reportViewing(); return sent.length; }
assert.equal(viewingCount(), 1);
assert.equal(sent[0].t, 'viewing');
ctx.document.visibilityState = 'hidden'; assert.equal(viewingCount(), 0);
ctx.document.visibilityState = 'visible'; assert.equal(viewingCount(), 1);
video.paused = true; assert.equal(viewingCount(), 0);
video.paused = false; video.readyState = 1; assert.equal(viewingCount(), 0);
video.readyState = 4; ctx.chControl.readyState = 'closed'; assert.equal(viewingCount(), 0);
ctx.chControl.readyState = 'open'; ctx.teardown();
assert.equal(viewingCount(), 0); assert.deepEqual(cleared, [10, 11]);
console.log('PASS: page syntax, 30 geometry cases, DPR-2 native size, scrolled/clamped input mapping, viewing policy and timer cleanup');

// Tiles over the video: order, removal in step with the frames, wrap-around.
{
  const names = ['resetTiles', 'onTileMessage', 'drawTile', 'eraseTiles', 'onFrameShown'];
  const source = script.match(/^\/\/ --- small changes[^]*?^\/\/ --- the remote pointer/m)[0];
  for (const n of names) assert.ok(source.includes(`function ${n}(`), n);
  const px = new Map(), key = (x, y) => x + ',' + y, sentOn = [];
  const each = (x, y, w, h, f) => { for (let j = y; j < y + h; j += 10) for (let i = x; i < x + w; i += 10) f(key(i, j)); };
  const tctx = vm.createContext({
    DataView, Uint8Array, Promise, performance: { now: () => tctx.time }, time: 0, pc: {}, chTiles: { readyState: 'open', send: m => sentOn.push(m) },
    video: {}, Blob: class { constructor(p) { this.id = p[0][0]; } },
    createImageBitmap: b => new Promise(r => setTimeout(() => r(b), b.id % 2 ? 5 : 0)),   // decoded out of order
    tileCanvas: { width: 100, height: 100, getContext: () => ({ clearRect: (...r) => each(...r, k => px.delete(k)),
      drawImage: (im, x, y) => each(x, y, 10, 10, k => px.set(k, im.id)) }) },
  });
  vm.runInContext(source.replace(/^let /gm, 'var ') , tctx);
  const settle = () => new Promise(r => setTimeout(r, 30));
  const tile = (seq, x, y, id) => { const b = new ArrayBuffer(14), d = new DataView(b); d.setUint8(0, 1); d.setUint32(1, seq); [x, y, 10, 10].forEach((v, i) => d.setUint16(5 + 2 * i, v)); d.setUint8(13, id); tctx.onTileMessage(b); };
  const erase = (before, frame, now, ...r) => { const b = new ArrayBuffer(10 + 2 * r.length), d = new DataView(b); d.setUint8(0, 2); d.setUint32(1, before); d.setUint32(5, frame); d.setUint8(9, now); r.forEach((v, i) => d.setUint16(10 + 2 * i, v)); tctx.onTileMessage(b); };
  tctx.onFrameShown({}); assert.equal(sentOn.length, 0, 'no tiles without frame timestamps');
  tctx.onFrameShown({ rtpTimestamp: 0xffffff00 }); tctx.onFrameShown({ rtpTimestamp: 0xffffff10 }); assert.deepEqual(sentOn, ['on']);
  tile(0, 0, 0, 1); tile(1, 0, 0, 2); tile(2, 50, 50, 3); await settle();
  assert.equal(px.get('0,0'), 2, 'the later tile is on top although it was decoded first');
  // A large change over the first tile; its frame, after the wrap, is not shown yet.
  erase(3, 0x20, 0, 0, 0, 40, 40); await settle();
  assert.equal(px.get('0,0'), 2, 'kept until the frame is shown');
  tile(3, 10, 0, 4); await settle();
  tctx.onFrameShown({ rtpTimestamp: 0xfffffff0 }); assert.equal(px.get('0,0'), 2, 'an earlier frame removes nothing');
  tctx.onFrameShown({ rtpTimestamp: 0x30 });
  assert.equal(px.has('0,0'), false, 'removed with the frame'); assert.equal(px.get('10,0'), 4, 'a newer tile stays'); assert.equal(px.get('50,50'), 3, 'tiles elsewhere stay'); assert.equal(tctx.tileCanvas.hidden, false);
  erase(4, 0x25, 0, 0, 0, 40, 40); await settle(); assert.equal(px.has('10,0'), false, 'its frame was shown already');
  erase(5, 0x9000, 0, 50, 50, 10, 10); await settle(); assert.equal(px.get('50,50'), 3);
  tctx.time = 2000; tctx.eraseTiles(); assert.equal(px.has('50,50'), false, 'not kept for ever without frames');
  tile(6, 50, 50, 9); erase(7, 0, 1, 0, 0, 65535 - 65535 % 10, 100); await settle(); assert.equal(px.size, 0, 'removed at once'); assert.equal(tctx.tileCanvas.hidden, true, 'an empty canvas is hidden');
  console.log('PASS: tiles over the video');
}
