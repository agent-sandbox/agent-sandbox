// The home page hero scene, drawn on a canvas: agents call the ApiServer,
// which runs sandboxes on the Workers of a Worker Pool; a second, fainter
// pool under it stands for more pools. Workers, sandboxes, the ApiServer and
// the agents lift and brighten under the pointer.
//
// Animations, all looping, all from one clock t (seconds) so no state builds
// up: the beams flow; requests (light dots) run from an agent through the
// ApiServer to a Worker; the agents blink; one sandbox at a time is used,
// times out and comes back; worker-06 drains and goes, worker-03 (Pending)
// moves into its place and back, and worker-06 returns. They play for every
// visitor, also with the system's reduce-motion setting on.
(function () {
  'use strict';

  // ---- Isometric geometry. ----
  const C = Math.cos(Math.PI / 6), S = 0.5;
  // o places a whole pool: o.wy moves it toward the front-left, o.dz down
  // the screen.
  const P = (x, y, z, o) => {
    const wy = o ? o.wy : 0, dz = o ? o.dz : 0;
    return [586 + (x - y - wy) * C, 244 + (x + y + wy) * S - (z || 0) + dz];
  };
  const FP = 104, GAP = 24, SH = 14, CS = 14, CG = 16;
  const M = (FP - (3 * CS + 2 * CG)) / 2;
  const AY = FP + GAP / 2, ZL = SH + 1; // the aisle the beams run along
  const LOWER = { wy: 0, dz: 36 }; // the second pool, just under the first
  const VIEW = [24, 118, 916, 500];
  const API_OUT = [443.3, 262.6]; // where the Worker beams leave the ApiServer

  const TEAL = '#1bc697', ORANGE = '#f47920', YELLOW = '#fdb733', PURPLE = '#b847f8', GREEN = '#84b82f';
  const BEAM = '#7ff5d2';
  const SANS = "Moire, -apple-system, BlinkMacSystemFont, 'Segoe UI', Helvetica, Arial, sans-serif";
  const MONO = 'Moire, ui-monospace, SFMono-Regular, Menlo, Consolas, monospace';
  const HOVER_MS = 250;
  const FLOW = 2.4; // seconds for a beam's dashes to move one period (40)

  // How nodes move under the pointer.
  const LIFT_WORKER = { y: -8, scale: 1.04, bright: 0.25 };
  const LIFT_CUBE = { y: -6, scale: 1.12, bright: 0.3 };
  const NUDGE_AGENT = { x: 4, scale: 1, bright: 0.4 };

  // ---- Small helpers. ----
  function shade(hex, f) {
    const n = parseInt(hex.slice(1), 16);
    const c = (v) => Math.min(255, Math.round(v * f)).toString(16).padStart(2, '0');
    return '#' + c(n >> 16) + c((n >> 8) & 255) + c(n & 255);
  }
  const clamp = (v) => Math.max(0, Math.min(1, v));
  // 0 before a, 1 after b, linear between
  const span = (t, a, b) => clamp((t - a) / (b - a));
  const smooth = (p) => p * p * (3 - 2 * p);
  const easeOut = (p) => 1 - Math.pow(1 - p, 3);
  // A repeatable random number in [0, 1) for an integer n and a salt.
  const rnd = (n, salt) => {
    const x = Math.sin(n * 127.1 + salt * 311.7) * 43758.5453;
    return x - Math.floor(x);
  };
  const lerp = (a, b, k) => [a[0] + (b[0] - a[0]) * k, a[1] + (b[1] - a[1]) * k];

  // A polyline with its length, and the point at a distance along it.
  function track(pts) {
    const lens = [];
    let total = 0;
    for (let i = 1; i < pts.length; i++) {
      const l = Math.hypot(pts[i][0] - pts[i - 1][0], pts[i][1] - pts[i - 1][1]);
      lens.push(l);
      total += l;
    }
    return {
      total,
      at(dist) {
        let d = Math.max(0, Math.min(total, dist));
        for (let i = 0; i < lens.length; i++) {
          if (d <= lens[i] || i === lens.length - 1) return lerp(pts[i], pts[i + 1], lens[i] ? d / lens[i] : 0);
          d -= lens[i];
        }
        return pts[pts.length - 1];
      },
    };
  }

  // A box's visible faces: left, right, top.
  function box(x, y, z, w, d, h, o) {
    const q = (pts) => pts.map((p) => P(p[0], p[1], p[2], o));
    return {
      l: q([[x, y + d, z + h], [x + w, y + d, z + h], [x + w, y + d, z], [x, y + d, z]]),
      r: q([[x + w, y, z + h], [x + w, y + d, z + h], [x + w, y + d, z], [x + w, y, z]]),
      t: q([[x, y, z + h], [x + w, y, z + h], [x + w, y + d, z + h], [x, y + d, z + h]]),
    };
  }

  // ---- Animation timelines. Each is a pure function of the clock. ----

  // worker-06 drains and goes; worker-03 moves into its place and back;
  // worker-06 comes back.
  const SWAP = 16;
  const SWAP_STEP = 128 * C; // one Worker place, across the screen
  function swap(clk) {
    const p = clk.t % SWAP;
    const out = 1 - span(p, 4.6, 5.6), back = span(p, 12.2, 13.4);
    return {
      // its sandboxes end one by one, then the Worker goes
      w6cubes: [0, 1, 2].map((k) => (p < 12 ? 1 - span(p, 1.5 + k, 2.3 + k) : back)),
      w6: p < 12 ? out : back,
      // 0 at home, 1 in worker-06's place
      w3: smooth(span(p, 6, 7.5)) * (1 - smooth(span(p, 10.5, 12))),
    };
  }
  // one row to the front: worker-03's place to worker-06's
  const w3shift = (k) => [-SWAP_STEP * k, 64 * k];

  // One sandbox at a time: in use (glowing, flickering), idle (dashed),
  // removed, empty for a while, then back, flying in from the left.
  const USE = 9;
  function useOf(clk, count) {
    if (!count) return null;
    const k = Math.floor(clk.t / USE);
    return { pick: Math.floor(rnd(k, 3) * count), p: clk.t - k * USE, k };
  }

  // Requests: a light dot from an agent to the ApiServer, then on to a Worker.
  const REQ_EVERY = 1.1, SPEED = 230, INSIDE = 0.3;

  // Blinks: closed for a moment at a random time in each period, sometimes twice.
  function blinking(clk, i) {
    const L = 2.8 + 1.8 * rnd(i, 1);
    const tt = clk.t + i * 1.37;
    const k = Math.floor(tt / L), p = tt - k * L;
    const at = 0.2 + rnd(k, i + 11) * (L - 0.8);
    return (p >= at && p < at + 0.14) || (rnd(k, i + 23) < 0.3 && p >= at + 0.26 && p < at + 0.4);
  }

  // ---- The scene: a list of nodes { paint(ctx, clk), kids?, hover?, shapes? }, in paint order. ----
  function build(d) {
    const nodes = [];
    const add = (n) => (nodes.push(n), n);
    const live = { used: [] }; // sandboxes the "in use" animation may pick

    // The lower pool first, so the upper one covers it: a bare, fainter floor.
    floor(d, add, LOWER, 0.3);
    floor(d, add, null, 1);
    const ws = {};
    [
      { cx: 0, cy: 0, name: 'worker-01', cubes: [[0, 0, TEAL], [0, 1, YELLOW], [1, 0, YELLOW], [1, 1, TEAL], [2, 0, PURPLE], [1, 2, YELLOW], [2, 1, TEAL], [2, 2, PURPLE, 'idle'], [0, 2, null, 'freed']] },
      { cx: 1, cy: 0, name: 'worker-02', cubes: [[0, 0, TEAL], [0, 1, YELLOW], [1, 0, PURPLE], [0, 2, TEAL, 'idle'], [1, 1, TEAL], [2, 0, ORANGE, 'svc'], [1, 2, YELLOW], [2, 1, ORANGE, 'svc'], [2, 2, null, 'freed']] },
      { cx: 0, cy: 1, name: 'worker-04', cubes: [[0, 0, YELLOW], [0, 1, TEAL, 'idle'], [0, 2, YELLOW], [1, 1, TEAL], [2, 0, TEAL], [1, 2, TEAL], [2, 1, TEAL], [2, 2, PURPLE, 'idle'], [1, 0, null, 'freed']] },
      { cx: 2, cy: 0, name: 'worker-03', state: 'pending' },
      { cx: 1, cy: 1, name: 'worker-05', cubes: [[0, 0, YELLOW, 'idle'], [0, 1, YELLOW], [1, 0, TEAL], [0, 2, TEAL], [1, 1, TEAL], [1, 2, PURPLE], [2, 1, ORANGE, 'svc'], [2, 0, null, 'freed'], [2, 2, null, 'freed']] },
      { cx: 2, cy: 1, name: 'worker-06', state: 'draining', cubes: [[0, 0, TEAL], [1, 2, TEAL], [2, 1, TEAL]] },
    ].forEach((w) => { ws[w.name] = add(worker(d, w, live)); });

    // worker-03 moves; worker-06 goes and comes back.
    ws['worker-03'].shift = (clk) => w3shift(swap(clk).w3);
    ws['worker-06'].alpha = (clk) => swap(clk).w6;
    ws['worker-06'].kids.forEach((c, k) => { c.alpha = (clk) => swap(clk).w6cubes[k]; });

    beams(d, add);
    apiServer(d, add);
    const agentList = agents(d, add);
    requests(d, add, agentList);
    callouts(d, add);
    useAnimation(d, live);
    return nodes;
  }

  function floor(d, add, o, alpha) {
    // The floor reaches 24 past the Workers on every side.
    const X1 = 2 * (FP + GAP) + FP + 24, Y1 = FP + GAP + FP + 24;
    const top = [P(-24, -24, 0, o), P(X1, -24, 0, o), P(X1, Y1, 0, o), P(-24, Y1, 0, o)];
    const left = [P(-24, Y1, 0, o), P(X1, Y1, 0, o), P(X1, Y1, -8, o), P(-24, Y1, -8, o)];
    const right = [P(X1, -24, 0, o), P(X1, Y1, 0, o), P(X1, Y1, -8, o), P(X1, -24, -8, o)];
    const corner = P(-24, Y1, -8, o);
    add({
      paint(ctx) {
        ctx.save();
        ctx.globalAlpha *= alpha;
        d.poly(left, '#0a1322', '#1f2f4b', 1);
        d.poly(right, '#08101d', '#1f2f4b', 1);
        d.poly(top, '#0d1729', '#1f2f4b', 1);
        ctx.transform(C, S, 0, 1, corner[0] + 12.2, corner[1] + 5.5);
        d.text('Worker Pool', 0, 0, { size: 7, fill: '#6b7891', font: MONO, spacing: 1.2 });
        ctx.restore();
      },
    });
  }

  function worker(d, w, live) {
    const x0 = w.cx * (FP + GAP), y0 = w.cy * (FP + GAP);
    const f = box(x0, y0, 0, FP, FP, SH);
    const state = w.state || 'ready';
    const led = { ready: GREEN, pending: YELLOW, draining: ORANGE }[state];
    const word = { ready: 'Ready', pending: 'Pending', draining: 'Draining' }[state];
    const ledAt = P(x0 + FP, y0 + FP - 12, SH / 2);
    const nameAt = P(x0 + FP, y0 + FP - 18, 4);
    const slots = {};
    const node = {
      hover: LIFT_WORKER,
      shapes: [f.l, f.r, f.t],
      top: P(x0 + FP / 2, y0 + FP / 2, SH),
      kids: [],
      paint(ctx) {
        if (state === 'pending') {
          // waiting for a node: a ghost
          ctx.save();
          ctx.globalAlpha *= 0.6;
          d.poly(f.l, '#0f1a2e', YELLOW, 1.2, [4, 4]);
          d.poly(f.r, '#0c1524', YELLOW, 1.2, [4, 4]);
          d.poly(f.t, '#14223a', YELLOW, 1.2, [4, 4]);
          d.text('+', node.top[0], node.top[1] + 4, { size: 16, weight: 700, fill: YELLOW, align: 'center' });
          ctx.restore();
        } else {
          d.poly(f.l, '#132139', '#2c4166', 1);
          d.poly(f.r, '#0e192c', '#2c4166', 1);
          d.poly(f.t, '#1b2c48', '#2c4166', 1);
          Object.values(slots).forEach((s) => d.poly(s.outline, null, '#2c4166', 1));
        }
        d.glow(led, 5, () => d.circle(ledAt[0], ledAt[1], 2.6, led));
        ctx.save();
        ctx.transform(C, -S, 0, 1, nameAt[0], nameAt[1]);
        d.text(w.name, 0, 0, { size: 7, fill: '#9fb0cc', font: MONO });
        ctx.font = `400 7px ${MONO}`;
        d.text(' ' + word, ctx.measureText(w.name).width, 0, { size: 7, fill: led, font: MONO });
        ctx.restore();
      },
    };
    if (state === 'pending') return node;
    // Slots back to front, so nearer sandboxes cover farther ones.
    const order = [];
    for (let i = 0; i < 3; i++) for (let j = 0; j < 3; j++) order.push([i, j]);
    order.sort((a, b) => a[0] + a[1] - (b[0] + b[1]));
    order.forEach(([i, j]) => {
      const sx = x0 + M + i * (CS + CG), sy = y0 + M + j * (CS + CG);
      slots[i + ',' + j] = {
        outline: [P(sx, sy, SH), P(sx + CS, sy, SH), P(sx + CS, sy + CS, SH), P(sx, sy + CS, SH)],
        faces: box(sx, sy, SH, CS, CS, CS),
      };
    });
    const cubes = {};
    (w.cubes || []).forEach((c) => { cubes[c[0] + ',' + c[1]] = c; });
    order.forEach(([i, j]) => {
      const c = cubes[i + ',' + j];
      if (!c) return;
      const n = cube(d, slots[i + ',' + j], c[2], c[3] || 'run', state === 'draining');
      node.kids.push(n);
      // only sandboxes on Ready Workers are picked for the "in use" animation
      if ((c[3] || 'run') === 'run' && state === 'ready') live.used.push(n);
    });
    return node;
  }

  // kind: run, idle (dashed: about to time out), svc (long-running, with a
  // halo) or freed (an empty slot after a kill).
  function cube(d, s, col, kind, draining) {
    const f = s.faces;
    if (kind === 'freed') return { paint() { d.poly(s.outline, null, '#9fb0cc', 1.2, [3, 3]); } };
    const n = {
      hover: LIFT_CUBE,
      shapes: [f.l, f.r, f.t],
      col,
      slot: s,
      paint(ctx) {
        ctx.save();
        if (draining) ctx.globalAlpha *= 0.28;
        solidOr(d, f, col, kind === 'idle');
        if (kind === 'svc') {
          const t = f.t;
          d.halo((t[0][0] + t[2][0]) / 2, (t[0][1] + t[2][1]) / 2, 13, 7, col, 0.5);
        }
        ctx.restore();
      },
    };
    return n;
  }

  // A sandbox's faces: filled, or dashed outlines when idle.
  function solidOr(d, f, col, dashed) {
    if (dashed) {
      [f.l, f.r, f.t].forEach((q) => d.poly(q, null, col, 0.9, [2, 2], 0.75));
    } else {
      d.poly(f.l, shade(col, 0.14), col, 0.9);
      d.poly(f.r, shade(col, 0.1), col, 0.9);
      d.poly(f.t, shade(col, 0.22), col, 0.9);
    }
  }

  function useAnimation(d, live) {
    const list = live.used;
    list.forEach((n, i) => {
      const f = n.slot.faces, col = n.col;
      // While it is the picked one, this draws the sandbox instead.
      const base = n.paint;
      n.paint = (ctx, clk) => {
        const u = useOf(clk, list.length);
        if (!u || u.pick !== i) return base(ctx, clk);
        const p = u.p;
        ctx.save();
        if (p < 4.5) {
          // in use: the whole sandbox glows and flickers
          const fl = 0.5 + 0.5 * Math.abs(Math.sin(clk.t * 7.3 + u.k)) * (0.6 + 0.4 * Math.sin(clk.t * 19.1));
          const k = span(p, 0, 0.25) * fl;
          ctx.save();
          ctx.shadowColor = col;
          ctx.shadowBlur = (6 + 10 * k) * d.unit();
          d.poly(f.l, shade(col, 0.14 + 0.35 * k), shade(col, 1 + 0.5 * k), 0.9 + 0.6 * k);
          d.poly(f.r, shade(col, 0.1 + 0.3 * k), shade(col, 1 + 0.5 * k), 0.9 + 0.6 * k);
          d.poly(f.t, shade(col, 0.22 + 0.45 * k), shade(col, 1 + 0.5 * k), 0.9 + 0.6 * k);
          ctx.restore();
        } else if (p < 6.5) {
          // idle: dashed, then removed
          ctx.globalAlpha *= 1 - span(p, 6, 6.5);
          solidOr(d, f, col, true);
        } else if (p < 7.4) {
          // empty slot
        } else {
          // back: flies in from the left, with a short glow as it lands
          const k = easeOut(span(p, 7.4, 8.2));
          ctx.globalAlpha *= k;
          ctx.translate(-150 * (1 - k), 0);
          const g = span(p, 7.9, 8.2) * (1 - span(p, 8.2, 8.9));
          if (g > 0) {
            ctx.shadowColor = col;
            ctx.shadowBlur = 12 * g * d.unit();
          }
          solidOr(d, f, col, false);
        }
        ctx.restore();
      };
    });
  }

  // Beams from the ApiServer along the aisles to each Worker. The live ones
  // flow; the ones to the Pending and Draining Workers stand still.
  const colAt = (x) => P(x * (FP + GAP) + FP / 2, AY, ZL);
  const branchAt = (x, r) => P(x * (FP + GAP) + FP / 2, r === 0 ? FP : FP + GAP, ZL);

  function beams(d, add) {
    add({
      paint(ctx, clk) {
        const t = clk.t;
        const live = (a, b, delay) => {
          d.line([a, b], TEAL, 1, null, 0.25);
          d.glow(BEAM, 5, () => d.line([a, b], BEAM, 1.6, [3, 9], 1, flow(t, delay)));
        };
        const still = (a, b, c, alpha) => d.line([a, b], c, 1.2, [3, 4], 0.45 * (alpha === undefined ? 1 : alpha));
        const dot = (p, c, alpha) => d.circle(p[0], p[1], 1.5, c, 0.6 * (alpha === undefined ? 1 : alpha));
        const sw = swap(clk);
        live(API_OUT, colAt(1), 0);
        still(colAt(1), colAt(2), '#6f7d96');
        [[0, 0, 0.3], [1, 0, 0.6], [0, 1, 1.2], [1, 1, 1.5]].forEach(([c, r, delay]) => {
          live(colAt(c), branchAt(c, r), delay);
          dot(branchAt(c, r), TEAL);
        });
        // worker-06's beam goes with it
        if (sw.w6 > 0) { still(colAt(2), branchAt(2, 1), ORANGE, sw.w6); dot(branchAt(2, 1), ORANGE, sw.w6); }
        // worker-03's beam follows it across the aisle
        const end3 = lerp(branchAt(2, 0), branchAt(2, 1), sw.w3);
        still(colAt(2), end3, YELLOW); dot(end3, YELLOW);
      },
    });
  }

  // The dash offset of a flowing beam at time t (seconds), as CSS
  // `stroke-dashoffset` from 0 to -40 every FLOW seconds.
  const flow = (t, delay) => -40 * ((((t + delay) / FLOW) % 1 + 1) % 1);

  function apiServer(d, add) {
    const top = [[330, 140], [482.4, 228], [385.4, 284], [233, 196]];
    const left = [[233, 196], [385.4, 284], [385.4, 296], [233, 208]];
    const right = [[482.4, 228], [385.4, 284], [385.4, 296], [482.4, 240]];
    add({
      hover: LIFT_WORKER,
      shapes: [top, left, right],
      paint(ctx) {
        d.halo(357.7, 242, 150, 52, TEAL, 0.22);
        d.poly(left, '#0b1622', '#2f6b5d', 1.2);
        d.poly(right, '#08111b', '#2f6b5d', 1.2);
        d.poly(top, '#0f1d2b', '#2f6b5d', 1.2);
        d.glow(TEAL, 5, () => d.poly(top, null, TEAL, 1.4, null, 0.8));
        ctx.save();
        ctx.transform(C, S, -C, S, 330, 140);
        d.text('Agent-Sandbox', 88, 20, { size: 11, weight: 800, fill: '#e8edf5', align: 'center', spacing: 1 });
        [
          ['schedule · warm Workers', '#2a2410', '#6b5a1c', YELLOW],
          ['network · sandbox traffic', '#24133a', '#5b2f86', '#d9a6ff'],
          ['lifecycle timeout · idleTimeout', '#12291a', '#2f6b3a', '#a8e07a'],
        ].forEach(([t, bg, line, fg], i) => {
          d.pill(15, 34 + i * 24, 150, 18, 5, bg, line);
          d.text(t, 88, 46.5 + i * 24, { size: 9.5, fill: fg, align: 'center', font: MONO });
        });
        ctx.restore();
        ctx.save();
        ctx.transform(C, S, 0, 1, 245.1, 211.2);
        d.text('N REPLICAS', 0, 0, { size: 6, fill: '#7fa89c', font: MONO, spacing: 1.2 });
        ctx.restore();
        for (let i = 0; i < 9; i++) {
          const x = 470.3 - i * 11.26, y = 244 + i * 6.5;
          d.line([[x, y], [x, y - 6]], '#1d3a35', 1.2);
        }
      },
    });
  }

  // Pixel sprites: '#' is the body, 'o' an eye.
  const SPRITES = {
    a: ['....#....', '..#####..', '.#o###o#.', '.#######.', '..#.#.#..', '#.#####.#', '#.#####.#', '..#...#..', '.##...##.'],
    b: ['..#...#..', '...#.#...', '.#######.', '.#o###o#.', '.#######.', '...###...', '#########', '#.#####.#', '..##.##..'],
    c: ['....#....', '...###...', '.#######.', '#o#####o#', '.#######.', '..#####..', '.#.###.#.', '.#.....#.', '##.....##'],
  };

  function agents(d, add) {
    const list = [
      { y: 234, sprite: 'a', color: ORANGE, name: 'Claude Code', pill: 'SDK', path: [[175.4, 252], [188.4, 252], [198.4, 252, 207, 247], [259, 217]], pillAt: [211.7, 226.5] },
      { y: 292, sprite: 'b', color: TEAL, name: 'Codex', pill: 'CLI', path: [[131, 310], [183.2, 310], [193.2, 310, 201.8, 305], [306.6, 244.5]], pillAt: [232.9, 269.2] },
      { y: 350, sprite: 'c', color: PURPLE, name: 'Your agent', pill: 'API', path: [[168, 368], [178, 368], [188, 368, 196.6, 363], [354.2, 272]], pillAt: [254.1, 312] },
    ];
    list.forEach((a, i) => {
      // the line to the ApiServer
      add({
        paint(ctx, clk) {
          const trace = () => {
            const p = a.path;
            ctx.beginPath();
            ctx.moveTo(p[0][0], p[0][1]);
            ctx.lineTo(p[1][0], p[1][1]);
            ctx.quadraticCurveTo(...p[2]);
            ctx.lineTo(p[3][0], p[3][1]);
          };
          trace();
          d.stroke('#3a2f5c', 1);
          d.glow(a.color, 5, () => { trace(); d.stroke(a.color, 1.8, [3, 9], 1, flow(clk.t, i * 0.4)); });
          d.glow(a.color, 5, () => d.circle(a.path[3][0], a.path[3][1], 2.4, a.color));
          d.pill(a.pillAt[0], a.pillAt[1], 34, 16, 8, '#0d1222', a.color);
          d.text(a.pill, a.pillAt[0] + 17, a.pillAt[1] + 11.5, { size: 9.5, weight: 700, fill: a.color, align: 'center', font: MONO });
        },
      });
      add({
        hover: NUDGE_AGENT,
        shapes: [[[36, a.y - 4], [180, a.y - 4], [180, a.y + 44], [36, a.y + 44]]],
        paint(ctx, clk) {
          d.halo(58, a.y + 40, 22, 5, a.color, 0.25);
          d.sprite(SPRITES[a.sprite], 40, a.y, 4, a.color, blinking(clk, i) ? a.color : '#ffffff');
          d.text(a.name, 86, a.y + 23, { size: 13, fill: '#e6e1ff' });
        },
        light() {
          d.sprite(SPRITES[a.sprite], 40, a.y, 4, '#ffffff', '#ffffff');
          d.text(a.name, 86, a.y + 23, { size: 13, fill: '#ffffff' });
        },
      });
    });
    add({
      hover: NUDGE_AGENT,
      shapes: [[[36, 418], [170, 418], [170, 464], [36, 464]]],
      paint(ctx, clk) {
        ctx.save();
        ctx.globalAlpha *= 0.55;
        // eyes are holes; a blink fills them
        [['a', YELLOW], ['b', GREEN], ['c', TEAL], ['a', ORANGE], ['b', PURPLE]].forEach(([s, c], i) => d.sprite(SPRITES[s], 40 + i * 26, 422, 2.2, c, blinking(clk, 3 + i) ? c : null));
        ctx.restore();
        d.text('+ any agent', 40, 460, { size: 10.5, fill: '#8a94a6', font: MONO });
      },
      light() {
        ['a', 'b', 'c', 'a', 'b'].forEach((s, i) => d.sprite(SPRITES[s], 40 + i * 26, 422, 2.2, '#ffffff', null));
        d.text('+ any agent', 40, 460, { size: 10.5, fill: '#ffffff', font: MONO });
      },
    });
    return list;
  }

  // Requests: every REQ_EVERY seconds (give or take) a light dot leaves a
  // random agent, runs along its line into the ApiServer, comes out on the
  // Worker beam and runs to a random Ready Worker, which lights up.
  function requests(d, add, agentList) {
    const sample = (p) => {
      const pts = [p[0], p[1]];
      const [cx, cy, x, y] = p[2];
      for (let k = 1; k <= 8; k++) {
        const u = k / 8;
        pts.push([(1 - u) * (1 - u) * p[1][0] + 2 * (1 - u) * u * cx + u * u * x, (1 - u) * (1 - u) * p[1][1] + 2 * (1 - u) * u * cy + u * u * y]);
      }
      pts.push(p[3]);
      return track(pts);
    };
    const ins = agentList.map((a) => sample(a.path));
    // Ready Workers by place.
    const targets = [[0, 0], [1, 0], [0, 1], [1, 1]].map(([c, r]) => track([API_OUT, colAt(c), branchAt(c, r)]));
    const top = [[0, 0], [1, 0], [0, 1], [1, 1]].map(([c, r]) => P(c * (FP + GAP) + FP / 2, r * (FP + GAP) + FP / 2, SH));
    add({
      paint(ctx, clk) {
        const t = clk.t;
        const last = Math.floor(t / REQ_EVERY);
        for (let n = last - 6; n <= last; n++) {
          if (n < 0) continue;
          const start = n * REQ_EVERY + rnd(n, 5) * 0.6;
          const a = Math.floor(rnd(n, 7) * 3);
          const w = Math.floor(rnd(n, 9) * 4);
          const tin = ins[a].total / SPEED, tout = targets[w].total / SPEED;
          const e = t - start;
          if (e < 0 || e > tin + INSIDE + tout + 0.6) continue;
          if (e < tin) {
            const pt = ins[a].at(e * SPEED);
            d.dot(pt[0], pt[1], agentList[a].color, span(e, 0, 0.15));
          } else if (e >= tin + INSIDE && e < tin + INSIDE + tout) {
            const pt = targets[w].at((e - tin - INSIDE) * SPEED);
            d.dot(pt[0], pt[1], BEAM, 1);
          } else if (e >= tin + INSIDE + tout) {
            // arrived: the Worker lights up
            const k = span(e, tin + INSIDE + tout, tin + INSIDE + tout + 0.6);
            const c = top[w];
            ctx.save();
            ctx.globalAlpha *= 1 - k;
            ctx.beginPath();
            ctx.ellipse(c[0], c[1], 20 + 40 * k, (20 + 40 * k) * 0.5, 0, 0, Math.PI * 2);
            ctx.strokeStyle = BEAM;
            ctx.lineWidth = 1.5;
            ctx.setLineDash([]);
            ctx.stroke();
            ctx.restore();
          }
        }
      },
    });
  }

  // Labels with a leader line to what they name.
  function callouts(d, add) {
    const list = [
      [[612, 251], 645, 204, 'start', 'Code · Browser · Service · Custom'],
      [[696.9, 300], 739, 258, 'start', 'Creating · in milliseconds'],
      [[722.8, 345], 777, 310, 'start', 'Service · long-running'],
      [[475.1, 360], 465, 476, 'end', 'Idle · removed after idleTimeout'],
      [[586, 424], 543, 518, 'end', 'Killed · capacity freed'],
      [[852.7, 436], 789, 510, 'start', 'Pending · scaling up', 'w3'],
      [[660.8, 519.2], 729, 566, 'start', 'Draining · replaced', 'w6'],
    ];
    add({
      paint(ctx, clk) {
        const sw = swap(clk);
        list.forEach(([p0, x, y, anchor, label, follows]) => {
          let p = p0, alpha = 1;
          // Pending points at worker-03 and moves with it; Draining goes with worker-06.
          if (follows === 'w3') { const s = w3shift(sw.w3); p = [p0[0] + s[0], p0[1] + s[1]]; }
          if (follows === 'w6') alpha = sw.w6;
          const tx = anchor === 'end' ? x + 5 : x - 5;
          ctx.save();
          ctx.globalAlpha *= 0.25 + 0.75 * alpha;
          d.text(label, x, y, { size: 12, fill: '#aeb8c8', font: MONO, align: anchor === 'end' ? 'right' : 'left' });
          ctx.globalAlpha = alpha;
          if (alpha > 0) {
            ctx.beginPath();
            ctx.moveTo(p[0], p[1]);
            ctx.quadraticCurveTo(p[0], y - 4, tx, y - 4);
            d.stroke('#9aa6bb', 1, null, 0.4);
            d.circle(p[0], p[1], 2.2, ORANGE, 0.85);
          }
          ctx.restore();
        });
      },
    });
  }

  // ---- Drawing helpers. ----
  // Blurred shapes are costly to draw every frame, so halos and the light
  // dots are drawn once into small images, kept per size and color.
  function painter(ctx, unit) {
    const cache = new Map();
    function sprite(key, w, h, draw) {
      const u = Math.max(1, Math.round(unit() * 4) / 4);
      const k = key + '@' + u;
      let img = cache.get(k);
      if (!img) {
        img = document.createElement('canvas');
        img.width = Math.ceil(w * u);
        img.height = Math.ceil(h * u);
        const c = img.getContext('2d');
        c.scale(u, u);
        draw(c, u);
        cache.set(k, img);
      }
      return img;
    }
    const d = {
      unit,
      clear() { cache.clear(); },
      poly(pts, fill, stroke, sw, dash, alpha) {
        ctx.save();
        if (alpha !== undefined) ctx.globalAlpha *= alpha;
        ctx.beginPath();
        ctx.moveTo(pts[0][0], pts[0][1]);
        for (let i = 1; i < pts.length; i++) ctx.lineTo(pts[i][0], pts[i][1]);
        ctx.closePath();
        if (fill) { ctx.fillStyle = fill; ctx.fill(); }
        if (stroke) {
          ctx.lineJoin = 'round';
          d.stroke(stroke, sw || 1, dash);
        }
        ctx.restore();
      },
      stroke(color, sw, dash, alpha, offset) {
        ctx.save();
        if (alpha !== undefined) ctx.globalAlpha *= alpha;
        ctx.strokeStyle = color;
        ctx.lineWidth = sw;
        ctx.setLineDash(dash || []);
        ctx.lineDashOffset = offset || 0;
        ctx.stroke();
        ctx.restore();
      },
      line(pts, color, sw, dash, alpha, offset) {
        ctx.beginPath();
        ctx.moveTo(pts[0][0], pts[0][1]);
        for (let i = 1; i < pts.length; i++) ctx.lineTo(pts[i][0], pts[i][1]);
        d.stroke(color, sw, dash, alpha, offset);
      },
      circle(x, y, r, fill, alpha) {
        ctx.save();
        if (alpha !== undefined) ctx.globalAlpha *= alpha;
        ctx.beginPath();
        ctx.arc(x, y, r, 0, Math.PI * 2);
        ctx.fillStyle = fill;
        ctx.fill();
        ctx.restore();
      },
      pill(x, y, w, h, r, fill, stroke) {
        ctx.beginPath();
        ctx.roundRect(x, y, w, h, r);
        ctx.fillStyle = fill;
        ctx.fill();
        d.stroke(stroke, 1);
      },
      text(t, x, y, o) {
        ctx.save();
        ctx.font = `${o.weight || 400} ${o.size}px ${o.font || SANS}`;
        ctx.fillStyle = o.fill;
        ctx.textAlign = o.align || 'left';
        if (o.spacing && 'letterSpacing' in ctx) ctx.letterSpacing = o.spacing + 'px';
        ctx.fillText(t, x, y);
        ctx.restore();
      },
      sprite(rows, x, y, px, body, eye) {
        rows.forEach((row, r) => {
          for (let c = 0; c < row.length; c++) {
            const ch = row[c];
            if (ch === '.' || (ch === 'o' && !eye)) continue;
            ctx.fillStyle = ch === 'o' ? eye : body;
            ctx.fillRect(x + c * px, y + r * px, px, px);
          }
        });
      },
      // A soft light around what draw() paints.
      glow(color, blur, draw) {
        ctx.save();
        ctx.shadowColor = color;
        ctx.shadowBlur = blur * unit();
        draw();
        ctx.restore();
      },
      // A blurred ellipse with no sharp edge (an SVG Gaussian blur of 10).
      halo(x, y, rx, ry, color, alpha) {
        const pad = 30, w = 2 * (rx + pad), h = 2 * (ry + pad);
        const img = sprite(`halo ${rx} ${ry} ${color}`, w, h, (c, u) => {
          const off = 100000;
          c.shadowColor = color;
          c.shadowBlur = 20 * u;
          c.shadowOffsetX = off * u;
          c.beginPath();
          c.ellipse(w / 2 - off, h / 2, rx, ry, 0, 0, Math.PI * 2);
          c.fillStyle = color;
          c.fill();
        });
        ctx.save();
        ctx.globalAlpha *= alpha;
        ctx.drawImage(img, x - w / 2, y - h / 2, w, h);
        ctx.restore();
      },
      // A light dot: white core, colored glow.
      dot(x, y, color, alpha) {
        const s = 24;
        const img = sprite(`dot ${color}`, s, s, (c, u) => {
          c.shadowColor = color;
          c.shadowBlur = 8 * u;
          c.fillStyle = color;
          c.beginPath();
          c.arc(s / 2, s / 2, 3, 0, Math.PI * 2);
          c.fill();
          c.shadowBlur = 0;
          c.fillStyle = '#ffffff';
          c.beginPath();
          c.arc(s / 2, s / 2, 1.8, 0, Math.PI * 2);
          c.fill();
        });
        ctx.save();
        ctx.globalAlpha *= alpha;
        ctx.drawImage(img, x - s / 2, y - s / 2, s, s);
        ctx.restore();
      },
    };
    return d;
  }

  // ---- Hover. ----
  function inside(poly, x, y) {
    let r = false;
    for (let i = 0, j = poly.length - 1; i < poly.length; j = i++) {
      const [xi, yi] = poly[i], [xj, yj] = poly[j];
      if ((yi > y) !== (yj > y) && x < ((xj - xi) * (y - yi)) / (yj - yi) + xi) r = !r;
    }
    return r;
  }
  function center(shapes) {
    let x0 = Infinity, y0 = Infinity, x1 = -Infinity, y1 = -Infinity;
    shapes.forEach((s) => s.forEach(([x, y]) => {
      x0 = Math.min(x0, x); y0 = Math.min(y0, y); x1 = Math.max(x1, x); y1 = Math.max(y1, y);
    }));
    return [(x0 + x1) / 2, (y0 + y1) / 2];
  }
  const ease = (p) => (p < 0.5 ? 2 * p * p : 1 - Math.pow(-2 * p + 2, 2) / 2);

  function Scene(root) {
    const canvas = root.querySelector('canvas');
    const ctx = canvas.getContext('2d');
    let scale = 1, dpr = 1, frame = 0, last = 0, visible = true;
    const clk = { t: 0 };
    const d = painter(ctx, () => scale * dpr);
    const nodes = build(d);
    // Every hoverable node with its nearest hoverable parent.
    const hoverables = [];
    (function walk(list, parent) {
      list.forEach((n) => {
        n.parent = parent;
        if (n.hover) {
          n.h = 0;
          n.target = 0;
          n.center = center(n.shapes);
          hoverables.push(n);
        }
        if (n.kids) walk(n.kids, n.hover ? n : parent);
      });
    })(nodes, null);

    // Where a node is now: its own move and its parents'; and whether it shows.
    const shiftOf = (n) => {
      let x = 0, y = 0;
      for (let m = n; m; m = m.parent) if (m.shift) { const s = m.shift(clk); x += s[0]; y += s[1]; }
      return [x, y];
    };
    const shown = (n) => {
      for (let m = n; m; m = m.parent) if (m.alpha && m.alpha(clk) <= 0) return false;
      return true;
    };

    function paint(n) {
      const a = n.alpha ? n.alpha(clk) : 1;
      if (a <= 0) return;
      ctx.save();
      if (a < 1) ctx.globalAlpha *= a;
      if (n.shift) { const s = n.shift(clk); ctx.translate(s[0], s[1]); }
      const k = n.hover && n.h > 0 ? ease(n.h) : 0;
      if (k) {
        const hv = n.hover, [cx, cy] = n.center;
        const s = 1 + (hv.scale - 1) * k;
        ctx.translate(cx + (hv.x || 0) * k, cy + (hv.y || 0) * k);
        ctx.scale(s, s);
        ctx.translate(-cx, -cy);
      }
      n.paint(ctx, clk);
      if (n.kids) n.kids.forEach(paint);
      // Brighten by adding light over the shape. (A canvas brightness
      // filter does the same but makes every frame slow.)
      if (k) {
        ctx.save();
        ctx.globalCompositeOperation = 'lighter';
        ctx.globalAlpha *= n.hover.bright * k * 0.4;
        if (n.light) n.light(ctx, clk);
        else n.shapes.forEach((q) => d.poly(q, '#ffffff'));
        ctx.restore();
      }
      ctx.restore();
    }

    function draw(now) {
      // draw(0) repaints without moving time on
      const dt = now && last ? Math.min(100, now - last) : 0;
      if (now) last = now;
      clk.t += dt / 1000; // stops while off screen
      hoverables.forEach((n) => {
        if (n.h !== n.target) {
          const step = dt / HOVER_MS;
          n.h = n.target > n.h ? Math.min(n.target, n.h + step) : Math.max(n.target, n.h - step);
        }
      });
      ctx.setTransform(1, 0, 0, 1, 0, 0);
      ctx.clearRect(0, 0, canvas.width, canvas.height);
      const k = scale * dpr;
      ctx.setTransform(k, 0, 0, k, -VIEW[0] * k, -VIEW[1] * k);
      nodes.forEach(paint);
    }

    // Repaint every frame while the scene is on screen.
    function loop(now) {
      frame = 0;
      draw(now);
      if (visible) frame = requestAnimationFrame(loop);
      else last = 0;
    }
    function kick() { if (!frame) frame = requestAnimationFrame(loop); }

    function resize() {
      const w = root.clientWidth;
      scale = w / VIEW[2];
      dpr = window.devicePixelRatio || 1;
      canvas.style.height = Math.round(VIEW[3] * scale) + 'px';
      canvas.width = Math.round(w * dpr);
      canvas.height = Math.round(VIEW[3] * scale * dpr);
      d.clear();
      draw(0);
    }

    // The topmost hoverable under the pointer, and its hoverable parents.
    canvas.addEventListener('pointermove', (e) => {
      const r = canvas.getBoundingClientRect();
      const x = VIEW[0] + (e.clientX - r.left) / scale;
      const y = VIEW[1] + (e.clientY - r.top) / scale;
      let hit = null;
      hoverables.forEach((n) => {
        if (!shown(n)) return;
        const [sx, sy] = shiftOf(n);
        if (n.shapes.some((s) => inside(s, x - sx, y - sy))) hit = n;
      });
      const on = new Set();
      for (let n = hit; n; n = n.parent) on.add(n);
      hoverables.forEach((n) => { n.target = on.has(n) ? 1 : 0; });
      canvas.style.cursor = hit ? 'pointer' : '';
      kick();
    });
    canvas.addEventListener('pointerleave', () => {
      hoverables.forEach((n) => { n.target = 0; });
      canvas.style.cursor = '';
      kick();
    });

    new ResizeObserver(resize).observe(root);
    new IntersectionObserver((entries) => {
      visible = entries[0].isIntersecting;
      if (visible) kick();
    }).observe(root);
    if (document.fonts) document.fonts.ready.then(() => draw(0));
    resize();
    kick();
  }

  function init() { document.querySelectorAll('[data-hero-scene]').forEach(Scene); }
  if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', init);
  else init();
})();
