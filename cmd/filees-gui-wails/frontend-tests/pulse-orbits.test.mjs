import test from 'node:test';
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {ORBIT_FPS, ORBITS, orbitAngles, initializePulseOrbits} from '../frontend/pulse-orbits.js';

function fakePage({reduced = false} = {}) {
  let now = 0;
  const intervals = new Map();
  let nextId = 1;
  const docListeners = {};
  const mediaListeners = [];
  const media = {matches: reduced, addEventListener: (_, f) => mediaListeners.push(f), removeEventListener() {}};
  const classes = new Set();
  const rings = ORBITS.map(() => ({style: {transform: '', removeProperty(name) { this[name] = ''; }}}));
  const card = {
    classList: {add: (c) => classes.add(c), remove: (c) => classes.delete(c), contains: (c) => classes.has(c), toggle: (c, on) => (on ? classes.add(c) : classes.delete(c))},
    querySelector: (selector) => rings[ORBITS.findIndex((o) => o.selector === selector)],
  };
  const win = {
    performance: {now: () => now},
    matchMedia: () => media,
    setInterval: (f, ms) => { intervals.set(nextId, {f, ms}); return nextId++; },
    clearInterval: (id) => intervals.delete(id),
    document: {hidden: false, addEventListener: (e, f) => { docListeners[e] = f; }, removeEventListener: (e) => { delete docListeners[e]; }},
  };
  const advance = (ms) => {
    for (let t = 0; t < ms; t += 1000 / ORBIT_FPS) {
      now += 1000 / ORBIT_FPS;
      for (const {f} of intervals.values()) f();
    }
  };
  const angle = (i) => Number(rings[i].style.transform.match(/-?[\d.]+/)?.[0] ?? NaN);
  return {card, win, rings, intervals, advance, angle, classes, media, mediaListeners, docListeners};
}

test('rings keep the CSS periods and directions', () => {
  assert.deepEqual(ORBITS.map((o) => [o.selector, o.periodMs, o.direction]),
    [['.orbit-a', 18000, 1], ['.orbit-b', 12000, -1], ['.orbit-c', 7500, 1]]);
  assert.deepEqual(orbitAngles(4500).map((a) => +a.toFixed(2)), [90, -135, 216]);
  const css = readFileSync(new URL('../frontend/app.css', import.meta.url), 'utf8');
  assert.match(css, /\.orbit-a\s*\{[^}]*animation:spin 18s linear infinite/);
  assert.match(css, /\.orbit-b\s*\{[^}]*animation:spin 12s linear infinite reverse/);
  assert.match(css, /\.orbit-c\s*\{[^}]*animation:spin 7\.5s linear infinite/);
  assert.match(css, /\.pulse-card\.orbits-timed \.pulse-orbit\s*\{[^}]*animation:\s*none/);
});

test('a 20 fps timer replaces the CSS animation', () => {
  const p = fakePage();
  initializePulseOrbits({card: p.card, win: p.win});
  assert.ok(p.classes.has('orbits-timed'));
  assert.equal(p.intervals.size, 1);
  assert.equal([...p.intervals.values()][0].ms, 1000 / 20);
  p.advance(4500);
  assert.ok(Math.abs(p.angle(0) - 90) < 0.01);
  assert.ok(Math.abs(p.angle(1) + 135) < 0.01);
});

test('sync pause freezes the rings and resumes without a jump', () => {
  const p = fakePage();
  initializePulseOrbits({card: p.card, win: p.win});
  p.advance(1000);
  const before = p.angle(0);
  p.classes.add('is-paused');
  p.advance(5000);
  assert.equal(p.angle(0), before);
  p.classes.delete('is-paused');
  p.advance(50);
  assert.ok(Math.abs(p.angle(0) - (before + 360 * 50 / 18000)) < 0.01);
});

test('hidden page and reduced motion stop the timer', () => {
  const p = fakePage();
  initializePulseOrbits({card: p.card, win: p.win});
  p.win.document.hidden = true;
  p.docListeners.visibilitychange();
  assert.equal(p.intervals.size, 0);
  p.win.document.hidden = false;
  p.docListeners.visibilitychange();
  assert.equal(p.intervals.size, 1);
  p.media.matches = true;
  p.mediaListeners.forEach((f) => f());
  assert.equal(p.intervals.size, 0);

  const r = fakePage({reduced: true});
  initializePulseOrbits({card: r.card, win: r.win});
  assert.equal(r.intervals.size, 0);
});

test('stopping restores the CSS fallback', () => {
  const p = fakePage();
  const stop = initializePulseOrbits({card: p.card, win: p.win});
  p.advance(500);
  stop();
  assert.equal(p.intervals.size, 0);
  assert.ok(!p.classes.has('orbits-timed'));
  assert.equal(p.rings[0].style.transform, '');
});
