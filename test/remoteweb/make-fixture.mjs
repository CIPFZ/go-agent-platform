// Generate a local, network-free fixture for Safari or another real browser.
// node test/remoteweb/make-fixture.mjs [output.html]
import { readFileSync, writeFileSync, mkdirSync } from 'node:fs';
import { resolve, dirname } from 'node:path';

const path = resolve(process.argv[2] || 'dist/remote-browser-check.html');
const html = readFileSync(new URL('../../internal/actions/remote/web/index.html', import.meta.url), 'utf8');
const bootstrap = `<script>
for (const key of ['localStorage', 'sessionStorage']) {
  const data = new Map();
  Object.defineProperty(window, key, { value: { getItem: k => data.get(k) ?? null, setItem: (k,v) => data.set(k,v) } });
}
window.fetch = async () => ({ headers: new Headers({ 'X-Agent-Version': 'local-fixture' }) });
window.RTCPeerConnection = class { constructor() { throw new Error('Network sessions are disabled in this fixture'); } };
</script>`;
const tests = `<style>
#check { position:fixed; right:12px; bottom:12px; z-index:100; width:580px; max-height:60vh; overflow:auto; padding:16px; background:#141a24; border:1px solid #718096; border-radius:8px; white-space:pre-wrap; font:13px/1.5 monospace; }
#check h2 { font:600 16px system-ui; margin:0 0 8px; }
</style><section id="check"><h2>Safari 本地回归（不连接远端）</h2><button id="runcheck">开始本地测试</button><pre id="results">等待开始</pre><div id="watchcount"></div><button id="stopcheck">结束测试</button></section>
<script>
const resultBox = document.getElementById('results'), checkButton = document.getElementById('runcheck');
let checkLines = [], viewingCount = 0, hiddenHeartbeats = 0, hiddenStart = null, hiddenAt = 0, sampleStream;
document.title = 'Safari 本地回归';
function note(s) { checkLines.push(s); resultBox.textContent = checkLines.join('\\n'); }
function check(name, ok) { note((ok ? 'PASS ' : 'FAIL ') + name); if (!ok) throw new Error(name); }
function settle() { return new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r))); }
checkButton.onclick = async () => {
  checkButton.disabled = true; checkLines = [];
  try {
    hide();
    $('host').textContent = '本地测试';
    note(navigator.userAgent);
    note('DPR=' + devicePixelRatio + '; fullscreen=' + !!document.documentElement.requestFullscreen + '; keyboardLock=' + !!navigator.keyboard?.lock);
    const canvas = document.createElement('canvas'); canvas.width = 2560; canvas.height = 1600;
    const g = canvas.getContext('2d');
    g.fillStyle = '#fff'; g.fillRect(0, 0, canvas.width, canvas.height); g.fillStyle = '#111';
    for (const size of [12,16,20,24,32,48]) {
      g.font = size + 'px sans-serif';
      g.fillText('字体与图标清晰度测试 — Remote desktop 0123456789 / ' + size + 'px', 60, size * 14);
    }
    for (let x = 60; x < 900; x += 2) g.fillRect(x, 800, 1, 120);
    sampleStream = canvas.captureStream(5);
    video.srcObject = sampleStream;
    await Promise.race([video.play(), new Promise((_, reject) => setTimeout(() => reject(new Error('Video play timed out')), 10000))]);
    session = { display: { x: -100, y: 50, w: 2560, h: 1600 } };
    chControl = { readyState: 'open', send: data => {
      if (JSON.parse(data).t === 'viewing') {
        viewingCount++;
        if (document.visibilityState !== 'visible') hiddenHeartbeats++;
      }
    } };
    check('本地视频播放 2560×1600', video.videoWidth === 2560 && video.videoHeight === 1600 && !video.paused);
    for (const mode of ['sharp','fit','pixel']) {
      $('fit').value = mode; $('fit').onchange(); await settle(); layoutPicture();
      const r = video.getBoundingClientRect(), p = picture();
      note(mode + ': ' + r.width.toFixed(2) + '×' + r.height.toFixed(2) + ' CSS px; 像素比例 ' + (p.k * devicePixelRatio * 100).toFixed(1) + '%');
      if (mode === 'pixel') check('1:1 像素尺寸', Math.abs(r.width * devicePixelRatio - 2560) < 1 && Math.abs(r.height * devicePixelRatio - 1600) < 1);
      else check(mode + ' 窗口适配', r.width <= stage.clientWidth + 1 && r.height <= stage.clientHeight + 1);
      if (mode === 'sharp') check('清晰优先不放大', r.width * devicePixelRatio <= 2561);
      const point = remotePoint({clientX:p.left + 500*p.k, clientY:p.top + 400*p.k});
      check(mode + ' 点击坐标', point.x === 400 && point.y === 450);
    }
    let before = viewingCount; reportViewing(); check('前台观看发送保活', viewingCount === before + 1);
    video.pause(); before = viewingCount; reportViewing(); check('暂停停止保活', viewingCount === before);
    await video.play(); $('fit').value = 'sharp'; $('fit').onchange();
    viewingTimer = setInterval(reportViewing, 1000);
    note('自动检查完成。可切换标签页后返回、调整窗口或全屏，检查下面的记录。');
  } catch (error) { note('ERROR ' + error.message); }
};
document.addEventListener('visibilitychange', () => {
  if (document.visibilityState === 'hidden') { hiddenStart = hiddenHeartbeats; hiddenAt = Date.now(); }
  else if (hiddenStart !== null && session) {
    // Browsers may also emit playing on return; do not assume exactly one
    // heartbeat between the visibility listeners. Check the actual send state.
    note((hiddenHeartbeats === hiddenStart ? 'PASS ' : 'FAIL ') + '后台无观看保活 (' + Math.round((Date.now()-hiddenAt)/1000) + ' 秒)');
    const before = viewingCount;
    setTimeout(() => {
      if (session && document.visibilityState === 'visible') note((viewingCount > before ? 'PASS ' : 'FAIL ') + '返回前台后恢复保活; paused=' + video.paused + '; readyState=' + video.readyState);
    }, 2200);
    hiddenStart = null;
  }
});
setInterval(() => {
  document.getElementById('watchcount').textContent = '观看保活次数：' + viewingCount + '；当前 ' + document.visibilityState;
}, 1000);
document.getElementById('stopcheck').onclick = () => {
  teardown(); if (sampleStream) sampleStream.getTracks().forEach(t => t.stop());
  note('测试结束，已清理本地视频和观看定时器。');
};
</script>`;
mkdirSync(dirname(path), { recursive: true });
writeFileSync(path, html.replace('<script>', bootstrap + '\n<script>').replace('</body>', tests + '\n</body>'));
console.log(path);
