// The home page hero background: dithered bands of light hanging from the
// top, densest at the top and fading out downward, in the abyss colors.
// A WebGL shader draws it in coarse cells (3 CSS px, 2 on small screens)
// that the browser scales up without smoothing, for a printed-pixel look.
// The bands drift slowly, in steps of 1/5 s, and bulge a little under the
// pointer. Without WebGL the hero keeps its plain background.
(function () {
  'use strict';

  const BG = '#00111d', INK_A = '#1bc697', INK_B = '#bdff00';
  const STRENGTH = 0.2; // how far a lit cell goes from the background to its ink
  const STEPS = 5;      // redraws per second of the drift

  const FRAG = `
precision mediump float;
uniform vec2 uRes;
uniform float uTime;
uniform vec3 uPtr;          // pointer x (0..1), y (0..1 from the top), strength
uniform vec3 uBg, uA, uB;
uniform float uStrength;
uniform float uSteps;

float hash(vec2 p) { return fract(sin(dot(p, vec2(12.9898, 78.233))) * 43758.5453); }
float noise(vec2 p) {
  vec2 i = floor(p), f = fract(p);
  f = f * f * (3.0 - 2.0 * f);
  return mix(mix(hash(i), hash(i + vec2(1.0, 0.0)), f.x), mix(hash(i + vec2(0.0, 1.0)), hash(i + vec2(1.0, 1.0)), f.x), f.y);
}
float fbm(vec2 p) {
  float s = 0.0, a = 0.5;
  for (int i = 0; i < 4; i++) { s += a * noise(p); p *= 2.03; a *= 0.5; }
  return s;
}
// Ordered dithering: the threshold of a cell in an 8x8 Bayer matrix.
float bayer2(vec2 a) { a = floor(a); return fract(a.x / 2.0 + a.y * a.y * 0.75); }
float bayer4(vec2 a) { return bayer2(0.5 * a) * 0.25 + bayer2(a); }
float bayer8(vec2 a) { return bayer4(0.5 * a) * 0.25 + bayer2(a); }

void main() {
  vec2 c = floor(gl_FragCoord.xy);
  // x from the left, y from the top, both 0..1; ar keeps the noise round
  vec2 uv = vec2(c.x / uRes.x, 1.0 - c.y / uRes.y);
  float ar = uRes.x / uRes.y;
  float t = floor(uTime * uSteps) / uSteps;

  // Four bands, each hanging from the top to a wavy lower edge. The
  // shorter ones are denser, so the top is densest. Inside a band the
  // light is strongest at its edge and thins out above it.
  float v = 0.0, mixAB = 0.0;
  for (int i = 0; i < 4; i++) {
    float fi = float(i);
    float level = 0.5 - 0.1 * fi;
    float edge = 0.1 + 0.13 * fi
      + (0.26 + 0.06 * fi) * (fbm(vec2(uv.x * ar * (2.6 - 0.35 * fi) + fi * 7.3 + t * (0.012 + 0.018 * fi), fi * 3.1)) - 0.5)
      + uPtr.z * (0.04 + 0.015 * fi) * exp(-pow((uv.x - uPtr.x) * ar / 0.22, 2.0));
    if (uv.y < edge) {
      float d = level * mix(1.0, 0.3, smoothstep(0.0, 0.18 + 0.05 * fi, edge - uv.y));
      if (d > v) { v = d; mixAB = fi / 3.0; }
    }
  }

  float lit = step(bayer8(c) + 0.008, v) * (0.85 + 0.15 * hash(c));
  vec3 ink = mix(uA, uB, mixAB);
  // lower down, the ink sinks almost into the background
  float fade = mix(1.0, 0.15, smoothstep(0.05, 0.45, uv.y));
  vec3 col = mix(uBg, ink, lit * uStrength * fade);
  gl_FragColor = vec4(col, 1.0);
}`;

  const rgb = (hex) => [1, 3, 5].map((i) => parseInt(hex.slice(i, i + 2), 16) / 255);

  function Dither(hero) {
    const canvas = hero.querySelector('.as-hero__dither');
    const gl = canvas && canvas.getContext('webgl', { antialias: false, alpha: false, preserveDrawingBuffer: false });
    if (!gl) return;
    const shader = (type, src) => {
      const s = gl.createShader(type);
      gl.shaderSource(s, src);
      gl.compileShader(s);
      return s;
    };
    const prog = gl.createProgram();
    gl.attachShader(prog, shader(gl.VERTEX_SHADER, 'attribute vec2 p; void main() { gl_Position = vec4(p, 0.0, 1.0); }'));
    gl.attachShader(prog, shader(gl.FRAGMENT_SHADER, FRAG));
    gl.linkProgram(prog);
    if (!gl.getProgramParameter(prog, gl.LINK_STATUS)) return;
    gl.useProgram(prog);
    // one triangle that covers the canvas
    gl.bindBuffer(gl.ARRAY_BUFFER, gl.createBuffer());
    gl.bufferData(gl.ARRAY_BUFFER, new Float32Array([-1, -1, 3, -1, -1, 3]), gl.STATIC_DRAW);
    const at = gl.getAttribLocation(prog, 'p');
    gl.enableVertexAttribArray(at);
    gl.vertexAttribPointer(at, 2, gl.FLOAT, false, 0, 0);
    const u = {};
    ['uRes', 'uTime', 'uPtr', 'uBg', 'uA', 'uB', 'uStrength', 'uSteps'].forEach((n) => { u[n] = gl.getUniformLocation(prog, n); });
    gl.uniform3fv(u.uBg, rgb(BG));
    gl.uniform3fv(u.uA, rgb(INK_A));
    gl.uniform3fv(u.uB, rgb(INK_B));
    gl.uniform1f(u.uStrength, STRENGTH);
    gl.uniform1f(u.uSteps, STEPS);
    canvas.classList.add('is-on');

    let time = 0, last = 0, frame = 0, step = -1, visible = true;
    const ptr = { x: 0.5, k: 0, tx: 0.5, tk: 0 };

    function resize() {
      const cell = hero.clientWidth < 700 ? 2 : 3;
      const cols = Math.ceil(hero.clientWidth / cell), rows = Math.ceil(hero.clientHeight / cell);
      canvas.width = cols;
      canvas.height = rows;
      canvas.style.width = cols * cell + 'px';
      canvas.style.height = rows * cell + 'px';
      gl.viewport(0, 0, cols, rows);
      gl.uniform2f(u.uRes, cols, rows);
      draw();
    }
    function draw() {
      gl.uniform1f(u.uTime, time);
      gl.uniform3f(u.uPtr, ptr.x, 0, ptr.k);
      gl.drawArrays(gl.TRIANGLES, 0, 3);
    }
    // The bands move in steps of 1/STEPS s, so most frames need no redraw;
    // only a moving pointer bulge asks for one in between.
    function loop(now) {
      frame = 0;
      const dt = last ? Math.min(0.1, (now - last) / 1000) : 0;
      last = now;
      time += dt;
      const px = ptr.x, pk = ptr.k;
      ptr.x += (ptr.tx - ptr.x) * 0.12;
      ptr.k += (ptr.tk - ptr.k) * 0.06;
      const s = Math.floor(time * STEPS);
      if (s !== step || Math.abs(ptr.x - px) > 1e-4 || Math.abs(ptr.k - pk) > 1e-4) {
        step = s;
        draw();
      }
      if (visible && !document.hidden) frame = requestAnimationFrame(loop);
      else last = 0;
    }
    const start = () => { if (!frame) frame = requestAnimationFrame(loop); };

    hero.addEventListener('pointermove', (e) => {
      const r = hero.getBoundingClientRect();
      ptr.tx = (e.clientX - r.left) / r.width;
      ptr.tk = 1;
    });
    hero.addEventListener('pointerleave', () => { ptr.tk = 0; });
    new ResizeObserver(resize).observe(hero);
    new IntersectionObserver((entries) => {
      visible = entries[0].isIntersecting;
      if (visible) start();
    }).observe(hero);
    document.addEventListener('visibilitychange', () => { if (!document.hidden) start(); });
    resize();
    start();
  }

  function init() { document.querySelectorAll('.as-hero').forEach(Dither); }
  if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', init);
  else init();
})();
