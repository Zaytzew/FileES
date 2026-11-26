// The three status rings rotate on a 20 fps timer instead of a CSS animation.
// While any CSS animation runs, WebView2 composes every display frame (60/s
// and more on faster screens). On the isolated panel (2026-11-26) the CSS
// rings cost 11–16% of a core in WebView2, the same motion at 20 fps about 8%.
// The owner judged 20 fps equal to the CSS motion on a 60 Hz screen and 15 fps
// too slow. Same periods and directions as the CSS fallback in app.css.
export const ORBIT_FPS = 20;
export const ORBITS = Object.freeze([
  { selector: ".orbit-a", periodMs: 18000, direction: 1 },
  { selector: ".orbit-b", periodMs: 12000, direction: -1 },
  { selector: ".orbit-c", periodMs: 7500, direction: 1 },
]);

export function orbitAngles(elapsedMs) {
  return ORBITS.map(({ periodMs, direction }) => direction * 360 * (elapsedMs % periodMs) / periodMs);
}

// Rotation advances only while the card is not paused (sync pause freezes the
// rings, as animation-play-state did), the page is visible and the system does
// not ask for reduced motion. Without this module the CSS animation remains.
export function initializePulseOrbits({ card = document.querySelector("#pulse-card"), win = window } = {}) {
  if (!card) return () => {};
  const rings = ORBITS.map(({ selector }) => card.querySelector(selector));
  const reduce = win.matchMedia ? win.matchMedia("(prefers-reduced-motion: reduce)") : null;
  let elapsed = 0;
  let last = win.performance.now();
  let timer = 0;
  const tick = () => {
    const now = win.performance.now();
    const step = now - last;
    last = now;
    if (card.classList.contains("is-paused")) return;
    elapsed += step;
    orbitAngles(elapsed).forEach((angle, i) => {
      if (rings[i]) rings[i].style.transform = `rotate(${angle.toFixed(2)}deg)`;
    });
  };
  const sync = () => {
    const run = !win.document.hidden && !(reduce && reduce.matches);
    if (run && !timer) {
      last = win.performance.now();
      tick();
      timer = win.setInterval(tick, 1000 / ORBIT_FPS);
    } else if (!run && timer) {
      win.clearInterval(timer);
      timer = 0;
    }
  };
  card.classList.add("orbits-timed");
  win.document.addEventListener("visibilitychange", sync);
  if (reduce && reduce.addEventListener) reduce.addEventListener("change", sync);
  sync();
  return () => {
    if (timer) win.clearInterval(timer);
    timer = 0;
    win.document.removeEventListener("visibilitychange", sync);
    if (reduce && reduce.removeEventListener) reduce.removeEventListener("change", sync);
    card.classList.remove("orbits-timed");
    rings.forEach((ring) => ring && ring.style.removeProperty("transform"));
  };
}
