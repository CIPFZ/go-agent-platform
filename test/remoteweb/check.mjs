// Browser regression checks without a remote desktop or network listener.
// Node 22+, Chrome: CHROME=/path/to/chrome node test/remoteweb/check.mjs
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { once } from 'node:events';

const html = readFileSync(new URL('../../internal/actions/remote/web/index.html', import.meta.url), 'utf8');
const profile = mkdtempSync(join(tmpdir(), 'vmagent-web-'));
const chrome = spawn(process.env.CHROME || '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome',
  ['--headless=new', '--no-first-run', '--no-default-browser-check', '--remote-debugging-pipe',
    '--autoplay-policy=no-user-gesture-required', `--user-data-dir=${profile}`, 'about:blank'],
  { stdio: ['ignore', 'ignore', 'pipe', 'pipe', 'pipe'] });
let serial = 0, buffer = '', errors = '', sessionId;
const pending = new Map();
chrome.stderr.on('data', (b) => { errors = (errors + b).slice(-4000); });
function fail(error) { for (const p of pending.values()) p.reject(error); pending.clear(); }
chrome.on('error', fail);
chrome.on('exit', (code, signal) => fail(new Error(`Chrome exited (${code ?? signal}): ${errors}`)));
chrome.stdio[4].on('data', (b) => {
  buffer += b;
  let end;
  while ((end = buffer.indexOf('\0')) >= 0) {
    const msg = JSON.parse(buffer.slice(0, end)); buffer = buffer.slice(end + 1);
    const p = pending.get(msg.id);
    if (p) { pending.delete(msg.id); msg.error ? p.reject(new Error(JSON.stringify(msg.error))) : p.resolve(msg.result); }
  }
});
function cdp(method, params = {}, target = sessionId) {
  return new Promise((resolve, reject) => {
    const id = ++serial;
    const timer = setTimeout(() => { pending.delete(id); reject(new Error(`${method} timed out: ${errors}`)); }, 10000);
    pending.set(id, { resolve: (v) => { clearTimeout(timer); resolve(v); }, reject: (e) => { clearTimeout(timer); reject(e); } });
    chrome.stdio[3].write(JSON.stringify({ id, method, params, ...(target ? { sessionId: target } : {}) }) + '\0');
  });
}
async function evaluate(expression) {
  const r = await cdp('Runtime.evaluate', { expression, awaitPromise: true, returnByValue: true });
  if (r.exceptionDetails) throw new Error(r.exceptionDetails.exception?.description || r.exceptionDetails.text);
  return r.result.value;
}

try {
  const { targetId } = await cdp('Target.createTarget', { url: 'about:blank' });
  ({ sessionId } = await cdp('Target.attachToTarget', { targetId, flatten: true }));
  // Supply only storage and probe responses; the real page script and browser
  // layout engine run unchanged. Canvas media avoids an external desktop.
  await evaluate(`
    for (const key of ['localStorage', 'sessionStorage']) {
      const data = new Map();
      Object.defineProperty(window, key, { value: { getItem: k => data.get(k) ?? null, setItem: (k,v) => data.set(k,v) } });
    }
    window.fetch = async () => ({ headers: new Headers({ 'X-Agent-Version': 'web-test' }) });
    document.open(); document.write(${JSON.stringify(html)}); document.close();
  `);
  await evaluate(`(async () => {
    hide();
    window.sampleCanvas = document.createElement('canvas');
    sampleCanvas.width = 2560; sampleCanvas.height = 1600;
    const g = sampleCanvas.getContext('2d');
    g.fillStyle = '#fff'; g.fillRect(0, 0, 2560, 1600);
    g.fillStyle = '#000'; g.font = '24px sans-serif'; g.fillText('Remote desktop 远程桌面', 100, 100);
    video.srcObject = sampleCanvas.captureStream(5); await video.play();
    session = { display: { x: -100, y: 50, w: 2560, h: 1600 } };
    window.sent = [];
    chControl = { readyState: 'open', send: s => sent.push(JSON.parse(s)) };
  })()`);
  for (const dpr of [1, 1.25, 1.5, 2, 3]) {
    for (const [width, height] of [[1440, 1000], [900, 650]]) {
      await cdp('Emulation.setDeviceMetricsOverride', { width, height, deviceScaleFactor: dpr, mobile: false });
      for (const mode of ['sharp', 'fit', 'pixel']) {
        const r = await evaluate(`(async () => {
          $('fit').value = ${JSON.stringify(mode)}; $('fit').onchange();
          await new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r)));
          layoutPicture();
          const p = picture(), r = video.getBoundingClientRect();
          return { width: r.width, height: r.height, left: r.left, top: r.top,
            availableW: stage.clientWidth, availableH: stage.clientHeight,
            point: remotePoint({ clientX: p.left + 123 * p.k, clientY: p.top + 234 * p.k }) };
        })()`);
        const fit = Math.min(r.availableW / 2560, r.availableH / 1600);
        const expected = mode === 'pixel' ? 1 / dpr : mode === 'fit' ? fit : Math.min(fit, 1 / dpr);
        assert.ok(Math.abs(r.width - 2560 * expected) < 0.1, `width: ${mode} DPR ${dpr}`);
        assert.ok(Math.abs(r.height - 1600 * expected) < 0.1, `height: ${mode} DPR ${dpr}`);
        assert.deepEqual(r.point, { x: 23, y: 284 }, `input mapping: ${mode} DPR ${dpr}`);
        if (mode === 'sharp' && expected === 1 / dpr) {
          assert.ok(Math.abs(r.left * dpr - Math.round(r.left * dpr)) < 0.05, 'pixel-aligned origin');
        }
      }
    }
  }
  // Scrolling a pixel-sized desktop must preserve remote input coordinates.
  await cdp('Emulation.setDeviceMetricsOverride', { width: 900, height: 650, deviceScaleFactor: 1, mobile: false });
  assert.deepEqual(await evaluate(`(() => {
    $('fit').value = 'pixel'; layoutPicture(); stage.scrollTo(200, 100);
    if (!stage.scrollLeft || !stage.scrollTop) throw new Error('desktop did not scroll');
    const p = picture(); return remotePoint({clientX: p.left + 500 * p.k, clientY: p.top + 400 * p.k});
  })()`), { x: 400, y: 450 });
  assert.equal(await evaluate(`sent.length = 0; reportViewing(); sent.filter(m => m.t === 'viewing').length`), 1);
  assert.equal(await evaluate(`video.pause(); sent.length = 0; reportViewing(); sent.length`), 0);
  await evaluate('video.play()');
  assert.equal(await evaluate(`
    Object.defineProperty(document, 'visibilityState', { configurable: true, value: 'hidden' });
    sent.length = 0; reportViewing(); sent.length;
  `), 0);
  assert.equal(await evaluate(`
    Object.defineProperty(document, 'visibilityState', { configurable: true, value: 'visible' });
    document.dispatchEvent(new Event('visibilitychange')); sent.length;
  `), 1);
  await evaluate('teardown()');
  assert.equal(await evaluate('sent.length = 0; reportViewing(); sent.length'), 0);
  console.log('PASS: 30 display configurations, pixel alignment, input coordinates, scrolling, and viewing lifecycle');
} finally {
  if (chrome.exitCode === null && chrome.signalCode === null) {
    const ended = once(chrome, 'exit'); chrome.kill(); await ended;
  }
  rmSync(profile, { recursive: true, force: true });
}
