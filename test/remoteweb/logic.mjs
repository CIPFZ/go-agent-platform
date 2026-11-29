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
const ctx = vm.createContext({
  $: () => fit, stage, video, window: { devicePixelRatio: 2 },
  document: { visibilityState: 'visible' }, applyCursor() {},
  session: { display: { x: -100, y: 50, w: 2560, h: 1600 } },
  chControl: { readyState: 'open', send: text => sent.push(JSON.parse(text)) },
  statsTimer: 10, viewingTimer: 11, clearInterval: id => cleared.push(id),
  pc: null, chInput: null, chPointer: null, down: new Set(), lastStats: null,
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
