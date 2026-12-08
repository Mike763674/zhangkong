// A stand-in for a full-screen terminal program that takes the mouse the
// way Claude Code 2.1.326 does on Windows (wheel: decay curve, base 3
// rows): alternate screen, mouse tracking with SGR reports. It logs every
// wheel report with the rows Claude Code would scroll for it, and every
// button press.
// Usage: node wheel-model.js LOGFILE [SECONDS] [lines|cc|usage]
//   cc:    the bottom looks like Claude Code's input box, cursor after "> "
//   usage: a usage panel instead, the cursor hidden where the input was
const fs = require('fs');
const log = process.argv[2];
const secs = Number(process.argv[3] || 90);
const layout = process.argv[4] || 'lines';
const out = fs.openSync(log, 'w');
const t0 = performance.now();

const st = { time: 0, mult: 3, dir: 0, frac: 0, base: 3 };
function rowsFor(dir, now) {
  const F = now - st.time, same = dir === st.dir;
  st.time = now; st.dir = dir;
  if (same && F < 5) return 1;
  if (!same || F > 500) { st.mult = Math.max(2, st.base); st.frac = 0; }
  else {
    const Ne = Math.pow(0.5, F / 150);
    const Ke = F >= 80 ? 3 : 36;
    st.mult = Math.min(Ke, 1 + (st.mult - 1) * Ne + 7 * Ne);
  }
  const xe = st.mult + st.frac, De = Math.floor(xe);
  st.frac = xe - De;
  return De;
}

let pos = 0; // rows scrolled up from the bottom
function draw() {
  const H = process.stdout.rows || 40, W = Math.min(process.stdout.columns || 80, 400);
  const rule = '─'.repeat(W);
  let bottom = [];
  let cursor = null;
  if (layout === 'cc') {
    bottom = ['', rule, '> ', rule, '  ⏵⏵ test status line'];
    cursor = [H - 2, 3]; // 1-based row, column after "> "
  } else if (layout === 'usage') {
    bottom = [rule, ' Settings:  Status   Config   Usage', '', ' Current session',
      ' █████▌                                  11% used', ' Resets 5pm', '',
      ' Current week (all models)', ' ██                                       4% used', ' Esc to cancel'];
    cursor = null;
  } else {
    bottom = [`wheel model: scrolled ${pos} rows`];
  }
  const h = H - bottom.length;
  let s = '\x1b[?25l\x1b[H';
  for (let i = 0; i < h; i++) s += `line ${String(100000 - pos - (h - 1 - i)).padStart(6)}`.padEnd(40) + '\x1b[K\r\n';
  s += bottom.map((l) => l + '\x1b[K').join('\r\n');
  if (cursor) s += `\x1b[${cursor[0]};${cursor[1]}H\x1b[?25h`;
  else s += `\x1b[${H - 3};1H`; // parked where an input would be, hidden
  process.stdout.write(s);
}

process.stdout.write('\x1b]0;palmdesk-wheel-test\x07\x1b[?1049h\x1b[?1003h\x1b[?1006h\x1b[2J');
process.stdin.setRawMode(true);
process.stdin.resume();
draw();
process.stdout.on('resize', draw);
process.stdin.on('data', (buf) => {
  const now = performance.now();
  const s = buf.toString('latin1');
  const re = /\x1b\[<(\d+);(\d+);(\d+)([Mm])/g;
  let m, evs = [];
  while ((m = re.exec(s))) {
    const b = Number(m[1]);
    if (b === 64 || b === 65) {
      const r = rowsFor(b === 64 ? -1 : 1, now);
      pos += b === 64 ? r : -r;
      evs.push(b === 64 ? r : -r);
    } else if (b < 32) {
      fs.writeSync(out, JSON.stringify({ t: Math.round(now - t0), btn: b, press: m[4] === 'M', x: +m[2], y: +m[3] }) + '\n');
    }
  }
  if (evs.length) {
    fs.writeSync(out, JSON.stringify({ t: Math.round(now - t0), n: evs.length, rows: evs }) + '\n');
    draw();
  }
  const rest = s.replace(/\x1b\[<\d+;\d+;\d+[Mm]/g, '');
  // Keys: Ctrl+C named, anything else only counted (a paste is the PC's
  // clipboard, which is none of the test's business).
  const named = { '\x03': 'ctrl-c', '\x16': 'ctrl-v', '\x1bv': 'alt-v' }[rest];
  if (rest.length) fs.writeSync(out, JSON.stringify({ t: Math.round(now - t0), keys: named || `${rest.length} chars` }) + '\n');
});
function quit() {
  process.stdout.write('\x1b[?1003l\x1b[?1006l\x1b[?25h\x1b[?1049l');
  fs.closeSync(out);
  process.exit(0);
}
setTimeout(quit, secs * 1000);
