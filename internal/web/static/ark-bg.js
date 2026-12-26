// ark-bg.js draws Ark's subtle procedural line-art backgrounds with zero external libraries:
//   1. Main page: organic wood grain (#ark-wood-grain-bg) using a 2D noise scalar field +
//      Marching Squares contour lines smoothed into quadratic Beziers, plus grain-aligned pore flecks.
//   2. Sidebar: layered botanical foliage (#ark-sidebar-leaves-bg) with 3 slender leaf species
//      (Olive/Laurel, Willow/Eucalyptus, Fern), one species per curving branch, and spatial
//      collision checks so leaves stay dense without clumping.
//
// Both generators are seeded from <html data-bg-seed="..."> (chosen once per Ark server boot)
// and cached in sessionStorage, so the art stays identical across every page & reload until
// Ark restarts. Library readers (/read/zim/...) don't load this script.
(function() {
  var rawSeed = parseInt(document.documentElement.getAttribute('data-bg-seed') || '1', 10);
  var bootSeed = (isFinite(rawSeed) && rawSeed > 0) ? (rawSeed >>> 0) : 1;
  var seedA = ((bootSeed % 9973) + 1) * 0.3713;
  var seedB = (((bootSeed >>> 11) % 9967) + 1) * 0.5197;
  var seedC = (((bootSeed >>> 21) % 4093) + 1) * 0.7319;

  function hash2(ix, iy) {
    var n = Math.sin((ix + seedA) * 127.1 + (iy + seedB) * 311.7 + seedC) * 43758.5453123;
    return n - Math.floor(n);
  }
  function hash1(n) {
    var x = Math.sin((n + seedC) * 91.3458 + 47.213 + seedA) * 47453.5453;
    return x - Math.floor(x);
  }
  function smoothstep(t) { return t * t * (3 - 2 * t); }
  function noise2(x, y) {
    var ix = Math.floor(x), iy = Math.floor(y);
    var fx = smoothstep(x - ix), fy = smoothstep(y - iy);
    var a = hash2(ix, iy), b = hash2(ix + 1, iy);
    var c = hash2(ix, iy + 1), d = hash2(ix + 1, iy + 1);
    return (a + (b - a) * fx) * (1 - fy) + (c + (d - c) * fx) * fy;
  }
  function fbm(x, y) {
    return noise2(x, y) * 0.62 +
      noise2(x * 2.03 + 11.4, y * 2.01 + 7.2) * 0.27 +
      noise2(x * 4.11 + 23.1, y * 3.97 + 19.7) * 0.11;
  }

  function cacheGet(key) {
    try { return sessionStorage.getItem(key); } catch (_) { return null; }
  }
  function cacheSet(key, val) {
    try {
      // shortcut: clear stale entries from a previous server boot only when quota is tight
      sessionStorage.setItem(key, val);
    } catch (_) {
      try {
        for (var i = sessionStorage.length - 1; i >= 0; i--) {
          var k = sessionStorage.key(i);
          if (k && (k.indexOf('ark_grain_') === 0 || k.indexOf('ark_leaves_') === 0)) {
            sessionStorage.removeItem(k);
          }
        }
        sessionStorage.setItem(key, val);
      } catch (_2) {}
    }
  }

  // ---- 1. Full-Page Marching-Squares Wood Grain SVG ----
  var grainSvg = document.getElementById('ark-wood-grain-bg');
  var mainCol = grainSvg ? grainSvg.parentElement : null;
  var lastGrainW = 0;
  var lastGrainGenH = 0;

  function bucketHeight(h) {
    return Math.ceil(Math.max(h, 256) / 256) * 256;
  }

  function screenFloorHeight() {
    var sh = (window.screen && window.screen.height) ? window.screen.height : 0;
    return Math.max(window.innerHeight || 0, sh);
  }

  function renderWoodGrain() {
    if (!grainSvg || !mainCol) return;
    var W = Math.ceil(mainCol.getBoundingClientRect().width || (window.innerWidth - 248));
    var contentH = Math.ceil(Math.max(mainCol.scrollHeight, document.documentElement.scrollHeight));
    var neededH = Math.max(contentH, screenFloorHeight());
    if (W < 40 || neededH < 40) return;

    // Keep SVG sized to container without regenerating when iOS/mobile toolbars resize innerHeight.
    if (W === lastGrainW && neededH <= lastGrainGenH) {
      grainSvg.style.height = Math.max(contentH, mainCol.clientHeight) + 'px';
      return;
    }

    var H = bucketHeight(neededH);
    lastGrainW = W;
    lastGrainGenH = H;

    var key = 'ark_grain_v1:' + bootSeed + ':' + W + 'x' + H;
    grainSvg.setAttribute('viewBox', '0 0 ' + W + ' ' + H);
    grainSvg.setAttribute('preserveAspectRatio', 'xMinYMin slice');
    grainSvg.style.width = W + 'px';
    grainSvg.style.height = Math.max(contentH, mainCol.clientHeight) + 'px';

    var cached = cacheGet(key);
    if (cached) {
      grainSvg.innerHTML = cached;
      return;
    }

    var knots = [];
    var bandH = 380;
    var bands = Math.ceil(H / bandH) + 2;
    for (var b = 0; b < bands; b++) {
      var count = hash1(b * 17 + 3) > 0.35 ? 2 : 1;
      for (var m = 0; m < count; m++) {
        var seed = b * 41 + m * 19 + 5;
        if (hash1(seed) < 0.22) continue;
        var ang = (hash1(seed + 1) - 0.5) * 0.48;
        knots.push({
          x: (0.07 + 0.86 * hash1(seed + 2)) * W,
          y: b * bandH + (0.12 + 0.76 * hash1(seed + 3)) * bandH,
          rx: 26 + 44 * hash1(seed + 4),
          ry: 65 + 110 * hash1(seed + 5),
          amp: (hash1(seed + 6) > 0.45 ? 1 : -1) * (2.6 + 3.4 * hash1(seed + 7)),
          cos: Math.cos(ang),
          sin: Math.sin(ang)
        });
      }
    }

    // Evaluate a 2D wood-ring "height field" on an 8px grid (12px on ultra-tall pages).
    // Think of it like a topographic map: slicing this field at evenly spaced levels
    // with Marching Squares naturally produces flowing cathedral arches that wrap around knots.
    var cell = H > 6000 ? 12 : 8;
    var cols = Math.ceil(W / cell) + 1;
    var rows = Math.ceil(H / cell) + 1;
    var field = new Float32Array(cols * rows);
    var minV = 1e9, maxV = -1e9;

    for (var r = 0; r < rows; r++) {
      var y = r * cell;
      for (var c = 0; c < cols; c++) {
        var x = c * cell;
        var warpX = (fbm(x * 0.0028, y * 0.00095) - 0.5) * 145;
        var warpY = (fbm(x * 0.0031 + 31.7, y * 0.0012 + 17.3) - 0.5) * 120;
        var wx = x + warpX, wy = y + warpY;

        var v = (x * 0.036)
          + (fbm(wx * 0.0042, wy * 0.00105) - 0.5) * 10.5
          + (noise2(x * 0.011 + 5.2, y * 0.0028 + 2.9) - 0.5) * 1.4;

        for (var k = 0; k < knots.length; k++) {
          var kn = knots[k];
          var dx = x - kn.x, dy = y - kn.y;
          if (Math.abs(dy) > kn.ry * 2.5 || Math.abs(dx) > kn.rx * 3.2) continue;
          var rx = (dx * kn.cos + dy * kn.sin) / kn.rx;
          var ry = (-dx * kn.sin + dy * kn.cos) / kn.ry;
          var d2 = rx * rx + ry * ry;
          if (d2 < 6.5) {
            v += kn.amp * Math.exp(-d2 * 0.85);
          }
        }
        field[r * cols + c] = v;
        if (v < minV) minV = v;
        if (v > maxV) maxV = v;
      }
    }

    var levelStep = 0.88;
    var firstLevel = Math.ceil(minV / levelStep) * levelStep;
    var pathStrs = [];

    function interp(x1, y1, v1, x2, y2, v2, iso) {
      var t = (iso - v1) / ((v2 - v1) || 1e-6);
      if (t < 0) t = 0; else if (t > 1) t = 1;
      return [x1 + (x2 - x1) * t, y1 + (y2 - y1) * t];
    }

    var levelIdx = 0;
    for (var iso = firstLevel; iso <= maxV; iso += levelStep, levelIdx++) {
      var segs = [];
      for (var r = 0; r < rows - 1; r++) {
        var y0 = r * cell, y1 = y0 + cell;
        var rowOff = r * cols, nextOff = rowOff + cols;
        for (var c = 0; c < cols - 1; c++) {
          var v0 = field[rowOff + c];
          var v1 = field[rowOff + c + 1];
          var v2 = field[nextOff + c + 1];
          var v3 = field[nextOff + c];
          var idx = (v0 >= iso ? 8 : 0) | (v1 >= iso ? 4 : 0) | (v2 >= iso ? 2 : 0) | (v3 >= iso ? 1 : 0);
          if (idx === 0 || idx === 15) continue;
          var x0 = c * cell, x1 = x0 + cell;
          var top = null, right = null, bot = null, left = null;
          var eT = function() { return top || (top = interp(x0, y0, v0, x1, y0, v1, iso)); };
          var eR = function() { return right || (right = interp(x1, y0, v1, x1, y1, v2, iso)); };
          var eB = function() { return bot || (bot = interp(x0, y1, v3, x1, y1, v2, iso)); };
          var eL = function() { return left || (left = interp(x0, y0, v0, x0, y1, v3, iso)); };
          switch (idx) {
            case 1: case 14: segs.push([eL(), eB()]); break;
            case 2: case 13: segs.push([eB(), eR()]); break;
            case 3: case 12: segs.push([eL(), eR()]); break;
            case 4: case 11: segs.push([eT(), eR()]); break;
            case 5: segs.push([eL(), eT()], [eB(), eR()]); break;
            case 6: case 9:  segs.push([eT(), eB()]); break;
            case 7: case 8:  segs.push([eL(), eT()]); break;
            case 10: segs.push([eL(), eB()], [eT(), eR()]); break;
          }
        }
      }
      if (!segs.length) continue;

      var ptMap = new Map();
      function pKey(p) { return Math.round(p[0] * 10) + ',' + Math.round(p[1] * 10); }
      for (var s = 0; s < segs.length; s++) {
        var ka = pKey(segs[s][0]), kb = pKey(segs[s][1]);
        if (!ptMap.has(ka)) ptMap.set(ka, []);
        if (!ptMap.has(kb)) ptMap.set(kb, []);
        ptMap.get(ka).push(s);
        ptMap.get(kb).push(s);
      }
      var used = new Uint8Array(segs.length);
      var dParts = [];
      for (var s = 0; s < segs.length; s++) {
        if (used[s]) continue;
        used[s] = 1;
        var chain = [segs[s][0], segs[s][1]];
        while (true) {
          var tail = chain[chain.length - 1];
          var list = ptMap.get(pKey(tail));
          var nextIdx = -1;
          if (list) {
            for (var li = 0; li < list.length; li++) {
              if (!used[list[li]]) { nextIdx = list[li]; break; }
            }
          }
          if (nextIdx === -1) break;
          used[nextIdx] = 1;
          var sa = segs[nextIdx][0], sb = segs[nextIdx][1];
          chain.push(pKey(sa) === pKey(tail) ? sb : sa);
        }
        while (true) {
          var head = chain[0];
          var list2 = ptMap.get(pKey(head));
          var prevIdx = -1;
          if (list2) {
            for (var li2 = 0; li2 < list2.length; li2++) {
              if (!used[list2[li2]]) { prevIdx = list2[li2]; break; }
            }
          }
          if (prevIdx === -1) break;
          used[prevIdx] = 1;
          var pa = segs[prevIdx][0], pb = segs[prevIdx][1];
          chain.unshift(pKey(pa) === pKey(head) ? pb : pa);
        }

        if (chain.length === 2) {
          dParts.push('M' + chain[0][0].toFixed(1) + ' ' + chain[0][1].toFixed(1) + 'L' + chain[1][0].toFixed(1) + ' ' + chain[1][1].toFixed(1));
        } else {
          var d = 'M' + chain[0][0].toFixed(1) + ' ' + chain[0][1].toFixed(1);
          for (var ci = 1; ci < chain.length - 1; ci++) {
            var mx = ((chain[ci][0] + chain[ci + 1][0]) * 0.5).toFixed(1);
            var my = ((chain[ci][1] + chain[ci + 1][1]) * 0.5).toFixed(1);
            d += 'Q' + chain[ci][0].toFixed(1) + ' ' + chain[ci][1].toFixed(1) + ' ' + mx + ' ' + my;
          }
          var lastPt = chain[chain.length - 1];
          d += 'L' + lastPt[0].toFixed(1) + ' ' + lastPt[1].toFixed(1);
          dParts.push(d);
        }
      }
      var sw = (0.82 + hash1(levelIdx * 13 + 2) * 0.62).toFixed(2);
      pathStrs.push('<path d="' + dParts.join('') + '" stroke-width="' + sw + '"/>');
    }

    // Sparse, delicate wood-pore flecks aligned with the local grain contour tangent
    var poreStrs = [];
    var poreCols = Math.max(4, Math.floor(W / 64));
    var poreRows = Math.max(4, Math.floor(H / 48));
    for (var pr = 0; pr < poreRows; pr++) {
      for (var pc = 0; pc < poreCols; pc++) {
        var ps = pr * 131 + pc * 53 + 19;
        if (hash1(ps) > 0.50) continue;
        var px = (pc + 0.15 + hash1(ps + 1) * 0.7) * (W / poreCols);
        var py = (pr + 0.15 + hash1(ps + 2) * 0.7) * (H / poreRows);
        var gc = Math.max(1, Math.min(cols - 2, Math.round(px / cell)));
        var gr = Math.max(1, Math.min(rows - 2, Math.round(py / cell)));
        var dvdx = field[gr * cols + (gc + 1)] - field[gr * cols + (gc - 1)];
        var dvdy = field[(gr + 1) * cols + gc] - field[(gr - 1) * cols + gc];
        var tx = -dvdy, ty = dvdx;
        if (ty < 0) { tx = -tx; ty = -ty; }
        var tMag = Math.hypot(tx, ty) || 1;
        var pLen = 3.5 + hash1(ps + 3) * 5.5;
        poreStrs.push('M' + px.toFixed(1) + ' ' + py.toFixed(1) + 'L' + (px + (tx / tMag) * pLen).toFixed(1) + ' ' + (py + (ty / tMag) * pLen).toFixed(1));
      }
    }

    var markup = '<g fill="none" stroke="currentColor" stroke-linecap="round" stroke-linejoin="round">' +
      pathStrs.join('') +
      '<path d="' + poreStrs.join('') + '" stroke-width="0.58" opacity="0.55"/>' +
      '</g>';
    grainSvg.innerHTML = markup;
    if (markup.length < 450000) cacheSet(key, markup);
  }

  // ---- 2. Layered Botanical Leaves-on-Branches SVG in Sidebar ----
  var leafSvg = document.getElementById('ark-sidebar-leaves-bg');
  var sidebar = document.getElementById('ark-sidebar');
  var lastLeafW = 0;
  var lastLeafGenH = 0;

  function sidebarContentHeight() {
    if (!sidebar) return 0;
    var maxBottom = 0;
    var children = sidebar.children;
    for (var i = 0; i < children.length; i++) {
      var ch = children[i];
      if (!ch || ch === leafSvg) continue;
      var b = ch.offsetTop + ch.offsetHeight;
      if (b > maxBottom) maxBottom = b;
    }
    return Math.ceil(maxBottom);
  }

  function renderSidebarLeaves() {
    if (!leafSvg || !sidebar) return;
    var W = Math.ceil(sidebar.clientWidth || 248);
    var contentH = sidebarContentHeight();
    var displayH = Math.max(contentH, sidebar.clientHeight || 0);
    var neededH = Math.max(displayH, screenFloorHeight());
    if (W < 40 || neededH < 40) return;

    // Avoid regenerating when mobile browser chrome collapses/expands during fast scrolling.
    if (W === lastLeafW && neededH <= lastLeafGenH) {
      leafSvg.style.height = displayH + 'px';
      return;
    }

    var H = bucketHeight(neededH);
    lastLeafW = W;
    lastLeafGenH = H;

    var key = 'ark_leaves_v1:' + bootSeed + ':' + W + 'x' + H;
    leafSvg.setAttribute('viewBox', '0 0 ' + W + ' ' + H);
    leafSvg.setAttribute('preserveAspectRatio', 'xMinYMin slice');
    leafSvg.style.width = W + 'px';
    leafSvg.style.height = displayH + 'px';

    var cached = cacheGet(key);
    if (cached) {
      leafSvg.innerHTML = cached;
      return;
    }

    var fgOut = [];
    var bgOut = [];
    var placedFg = [];
    var placedBg = [];
    var cellSize = 58;
    var gridCols = Math.max(1, Math.ceil(W / cellSize));
    var gridRows = Math.max(1, Math.ceil(H / cellSize));
    var cellCounts = new Uint16Array(gridCols * gridRows);

    // Spatial collision check: keeps foliage lush across the sidebar without overlapping
    // into messy blobs. Foreground and background layers use separate lists so softer
    // background sprigs (42% opacity) can peek naturally behind foreground leaves.
    function canPlace(cx, cy, r, branchId, sameBranchFactor, isBg) {
      if (cx < -10 || cx > W + 10 || cy < -10 || cy > H + 10) return false;
      var list = isBg ? placedBg : placedFg;
      for (var k = 0; k < list.length; k++) {
        var p = list[k];
        var factor = (p.b === branchId) ? sameBranchFactor : 0.64;
        var minDist = (r + p.r) * factor;
        var dx = cx - p.x, dy = cy - p.y;
        if (dx * dx + dy * dy < minDist * minDist) return false;
      }
      return true;
    }

    function recordLeaf(cx, cy, r, branchId, isBg) {
      (isBg ? placedBg : placedFg).push({ x: cx, y: cy, r: r, b: branchId });
      if (!isBg) {
        var gx = Math.max(0, Math.min(gridCols - 1, Math.floor(cx / cellSize)));
        var gy = Math.max(0, Math.min(gridRows - 1, Math.floor(cy / cellSize)));
        cellCounts[gy * gridCols + gx]++;
      }
    }

    function fmtPoint(pt) {
      return pt[0].toFixed(1) + ' ' + pt[1].toFixed(1);
    }

    // Individual leaf-species renderers (each gets local-space helper `at(along, across)`).
    function drawOliveLeaf(x, y, at, curveBias, targetOut) {
      var stemEnd = at(0.10, 0);
      var tip = at(1.0, curveBias * 0.14);
      targetOut.push('<path d="M' + x.toFixed(1) + ' ' + y.toFixed(1) + ' L' + fmtPoint(stemEnd) +
        ' C' + fmtPoint(at(0.36, 1.02)) + ',' + fmtPoint(at(0.74, 0.72 + curveBias * 0.12)) + ',' + fmtPoint(tip) +
        ' C' + fmtPoint(at(0.74, -0.72 + curveBias * 0.12)) + ',' + fmtPoint(at(0.36, -1.02)) + ',' + fmtPoint(stemEnd) + '" stroke-width="0.9"/>');
      // Center midrib + two delicate lateral veins
      targetOut.push('<path d="M' + fmtPoint(stemEnd) + ' Q' + fmtPoint(at(0.55, curveBias * 0.08)) + ' ' + fmtPoint(at(0.88, curveBias * 0.12)) +
        ' M' + fmtPoint(at(0.38, 0.02)) + ' L' + fmtPoint(at(0.62, 0.44)) +
        ' M' + fmtPoint(at(0.52, -0.02)) + ' L' + fmtPoint(at(0.74, -0.38)) + '" stroke-width="0.52"/>');
    }

    function drawWillowLeaf(x, y, at, curveBias, targetOut) {
      var stemEnd = at(0.08, 0);
      var tip = at(1.0, curveBias * 0.55);
      targetOut.push('<path d="M' + x.toFixed(1) + ' ' + y.toFixed(1) + ' L' + fmtPoint(stemEnd) +
        ' C' + fmtPoint(at(0.30, 0.96 + curveBias * 0.22)) + ',' + fmtPoint(at(0.68, 0.52 + curveBias * 0.46)) + ',' + fmtPoint(tip) +
        ' C' + fmtPoint(at(0.68, -0.52 + curveBias * 0.34)) + ',' + fmtPoint(at(0.30, -0.96 + curveBias * 0.12)) + ',' + fmtPoint(stemEnd) + '" stroke-width="0.88"/>');
      targetOut.push('<path d="M' + fmtPoint(stemEnd) + ' Q' + fmtPoint(at(0.52, curveBias * 0.28)) + ' ' + fmtPoint(at(0.88, curveBias * 0.48)) + '" stroke-width="0.5"/>');
    }

    function drawFernPinna(x, y, at, curveBias, targetOut) {
      var tip = at(1.0, curveBias * 0.22);
      targetOut.push('<path d="M' + x.toFixed(1) + ' ' + y.toFixed(1) +
        ' C' + fmtPoint(at(0.28, 0.96)) + ',' + fmtPoint(at(0.72, 0.68 + curveBias * 0.16)) + ',' + fmtPoint(tip) +
        ' C' + fmtPoint(at(0.72, -0.64 + curveBias * 0.14)) + ',' + fmtPoint(at(0.28, -0.92)) + ',' + x.toFixed(1) + ' ' + y.toFixed(1) + '" stroke-width="0.84"/>');
      targetOut.push('<path d="M' + x.toFixed(1) + ' ' + y.toFixed(1) + ' L' + fmtPoint(at(0.82, curveBias * 0.18)) + '" stroke-width="0.48"/>');
    }

    // Species: 0 = Olive/Laurel, 1 = Willow/Eucalyptus, 2 = Fern frondlet
    function drawLeaf(x, y, angle, length, halfWidth, species, curveBias, branchId, targetOut) {
      var isBg = (targetOut === bgOut);
      var cos = Math.cos(angle), sin = Math.sin(angle);
      var perpX = -sin, perpY = cos;
      var at = function(along, across) {
        return [x + cos * (length * along) + perpX * (halfWidth * across), y + sin * (length * along) + perpY * (halfWidth * across)];
      };
      var mid = at(0.52, curveBias * 0.14);
      var collisionRadius = species === 2 ? (length * 0.32) : Math.max(halfWidth * 0.95, length * 0.28);
      var sameBranchFactor = species === 2 ? 0.44 : 0.58;
      if (!canPlace(mid[0], mid[1], collisionRadius, branchId, sameBranchFactor, isBg)) return false;
      recordLeaf(mid[0], mid[1], collisionRadius, branchId, isBg);

      if (species === 0) drawOliveLeaf(x, y, at, curveBias, targetOut);
      else if (species === 1) drawWillowLeaf(x, y, at, curveBias, targetOut);
      else drawFernPinna(x, y, at, curveBias, targetOut);
      return true;
    }

    function cubicPt(p0, p1, p2, p3, t) {
      var u = 1 - t;
      return [
        u*u*u*p0[0] + 3*u*u*t*p1[0] + 3*u*t*t*p2[0] + t*t*t*p3[0],
        u*u*u*p0[1] + 3*u*u*t*p1[1] + 3*u*t*t*p2[1] + t*t*t*p3[1]
      ];
    }
    function cubicTan(p0, p1, p2, p3, t) {
      var u = 1 - t;
      return [
        3*u*u*(p1[0]-p0[0]) + 6*u*t*(p2[0]-p1[0]) + 3*t*t*(p3[0]-p2[0]),
        3*u*u*(p1[1]-p0[1]) + 6*u*t*(p2[1]-p1[1]) + 3*t*t*(p3[1]-p2[1])
      ];
    }
    function cubicLen(p0, p1, p2, p3) {
      var len = 0, prev = p0;
      for (var i = 1; i <= 12; i++) {
        var cur = cubicPt(p0, p1, p2, p3, i / 12);
        len += Math.hypot(cur[0] - prev[0], cur[1] - prev[1]);
        prev = cur;
      }
      return len;
    }

    var nextBranchId = 1;
    function drawCubicBranch(p0, p1, p2, p3, seed, sw, species, targetOut) {
      var branchId = nextBranchId++;
      targetOut.push('<path d="M' + p0[0].toFixed(1) + ' ' + p0[1].toFixed(1) +
        ' C' + p1[0].toFixed(1) + ' ' + p1[1].toFixed(1) + ',' + p2[0].toFixed(1) + ' ' + p2[1].toFixed(1) + ',' + p3[0].toFixed(1) + ' ' + p3[1].toFixed(1) +
        '" stroke-width="' + sw + '"/>');

      var bLen = cubicLen(p0, p1, p2, p3);
      var branchScale = Math.max(0.86, Math.min(1.14, 0.84 + bLen / 720));

      if (species === 2) {
        var pairs = Math.max(6, Math.min(15, Math.round(bLen / 13)));
        for (var i = 1; i <= pairs; i++) {
          var t = 0.08 + (i / (pairs + 0.6)) * 0.86;
          var pt = cubicPt(p0, p1, p2, p3, t);
          var tan = cubicTan(p0, p1, p2, p3, t);
          var baseAng = Math.atan2(tan[1], tan[0]);
          var taper = (t < 0.25 ? (0.76 + (t / 0.25) * 0.24) : (1.0 - ((t - 0.25) / 0.75) * 0.56));
          var len = (13.0 + hash1(seed + i * 11) * 2.0) * branchScale * taper;
          var wid = len * 0.24;
          var spread = 0.92 - t * 0.24;
          drawLeaf(pt[0], pt[1], baseAng + spread, len, wid, 2, -0.35, branchId, targetOut);
          drawLeaf(pt[0], pt[1], baseAng - spread, len, wid, 2, 0.35, branchId, targetOut);
        }
        var endTanF = cubicTan(p0, p1, p2, p3, 0.99);
        var endAngF = Math.atan2(endTanF[1], endTanF[0]);
        var tipF = 9.5 * branchScale;
        drawLeaf(p3[0], p3[1], endAngF, tipF, tipF * 0.25, 2, 0.0, branchId, targetOut);
        return;
      }

      var spacing = species === 0 ? 18 : 19;
      var leafCount = Math.max(4, Math.min(12, Math.round(bLen / spacing)));
      var baseLen = species === 0 ? 15.5 : 19.5;
      var widRatio = species === 0 ? 0.31 : 0.175;

      for (var i = 1; i <= leafCount; i++) {
        var t = (i / (leafCount + 0.85)) + (hash1(seed + i * 3) - 0.5) * 0.025;
        t = Math.max(0.08, Math.min(0.93, t));
        var pt = cubicPt(p0, p1, p2, p3, t);
        var tan = cubicTan(p0, p1, p2, p3, t);
        var baseAng = Math.atan2(tan[1], tan[0]);

        var posEnv = 0.80 + 0.24 * Math.sin(Math.pow(t, 0.85) * Math.PI);
        var len = (baseLen + hash1(seed + i * 11) * 2.8) * branchScale * posEnv;
        var wid = len * (widRatio + (hash1(seed + i * 13) - 0.5) * 0.03);
        var side = (i % 2 === 0 ? 1 : -1);
        var spread = (species === 0 ? (0.56 + hash1(seed + i * 7) * 0.32) : (0.42 + hash1(seed + i * 7) * 0.34)) * side;
        var curveBias = (hash1(seed + i * 17) - 0.5) * (species === 1 ? 0.95 : 0.45);

        drawLeaf(pt[0], pt[1], baseAng + spread, len, wid, species, curveBias, branchId, targetOut);
        if ((species === 0 && hash1(seed + i * 19) > 0.25) || (species === 1 && hash1(seed + i * 19) > 0.45)) {
          var oppLen = len * (0.90 + hash1(seed + i * 31) * 0.12);
          drawLeaf(pt[0], pt[1], baseAng - spread * (0.88 + hash1(seed + i * 23) * 0.18), oppLen, oppLen * widRatio, species, -curveBias * 0.75, branchId, targetOut);
        }
      }

      var endTan = cubicTan(p0, p1, p2, p3, 0.99);
      var endAng = Math.atan2(endTan[1], endTan[0]);
      var tipLen = baseLen * 0.78 * branchScale;
      drawLeaf(p3[0], p3[1], endAng, tipLen, tipLen * widRatio, species, 0.15, branchId, targetOut);
    }

    // 1. Stratified alternating foreground branches
    var step = 50;
    var count = Math.ceil(H / step) + 2;
    for (var i = 0; i < count; i++) {
      var fromLeft = (i % 2 === 0);
      var s = i * 43 + 17;
      var y0 = i * step + (hash1(s) - 0.5) * 26;
      var x0 = fromLeft ? -6 : (W + 6);
      var dir = fromLeft ? 1 : -1;

      var entryAng = dir === 1 ? ((hash1(s + 1) - 0.52) * 2.15) : (Math.PI - (hash1(s + 1) - 0.52) * 2.15);
      var reach = (0.62 + hash1(s + 2) * 0.32) * W;
      var x3 = fromLeft ? reach : (W - reach);
      var y3 = y0 + (hash1(s + 3) - 0.55) * 185;

      var swirl = (hash1(s + 4) - 0.5) * 195;
      var h1 = 76 + hash1(s + 5) * 72;
      var h2 = 62 + hash1(s + 6) * 76;
      var exitAng = entryAng + (hash1(s + 13) - 0.5) * 2.4;
      var p1 = [x0 + Math.cos(entryAng) * h1, y0 + Math.sin(entryAng) * h1 + swirl * 0.42];
      var p2 = [x3 - Math.cos(exitAng) * h2, y3 - Math.sin(exitAng) * h2 - swirl * 0.62];

      var species = (i + Math.floor(hash1(s + 7) * 2)) % 3;
      drawCubicBranch([x0, y0], p1, p2, [x3, y3], s, '1.2', species, fgOut);

      if (species !== 2 || hash1(s + 12) > 0.65) {
        var splitT = 0.32 + hash1(s + 8) * 0.28;
        var sp = cubicPt([x0, y0], p1, p2, [x3, y3], splitT);
        var st = cubicTan([x0, y0], p1, p2, [x3, y3], splitT);
        var sAng = Math.atan2(st[1], st[0]) + (hash1(s + 9) > 0.5 ? 1 : -1) * (0.68 + hash1(s + 10) * 0.55);
        var sLen = 68 + hash1(s + 11) * 64;
        var sx3 = Math.max(12, Math.min(W - 12, sp[0] + Math.cos(sAng) * sLen));
        var sy3 = sp[1] + Math.sin(sAng) * sLen;
        var sc1 = [sp[0] + Math.cos(sAng - 0.85) * (sLen * 0.58), sp[1] + Math.sin(sAng - 0.85) * (sLen * 0.58)];
        var sc2 = [sx3 - Math.cos(sAng + 1.05) * (sLen * 0.52), sy3 - Math.sin(sAng + 1.05) * (sLen * 0.52)];
        drawCubicBranch(sp, sc1, sc2, [sx3, sy3], s + 300, '0.92', species, fgOut);
      }
    }

    // 2. Soft background depth layer (42% opacity) + sparse-cell sprigs
    var bgStep = 92;
    var bgCount = Math.ceil(H / bgStep) + 1;
    for (var bi = 0; bi < bgCount; bi++) {
      var bLeft = (bi % 2 === 1);
      var bs = bi * 67 + 503;
      var by0 = bi * bgStep + (hash1(bs) - 0.5) * 36;
      var bx0 = bLeft ? -6 : (W + 6);
      var bDir = bLeft ? 1 : -1;
      var bAng = bDir === 1 ? ((hash1(bs + 1) - 0.5) * 1.8) : (Math.PI - (hash1(bs + 1) - 0.5) * 1.8);
      var bReach = (0.55 + hash1(bs + 2) * 0.36) * W;
      var bx3 = bLeft ? bReach : (W - bReach);
      var by3 = by0 + (hash1(bs + 3) - 0.5) * 140;
      var bSwirl = (hash1(bs + 4) - 0.5) * 165;
      var bp1 = [bx0 + Math.cos(bAng) * 85, by0 + Math.sin(bAng) * 85 + bSwirl * 0.4];
      var bp2 = [bx3 - bDir * 68, by3 - bSwirl * 0.55];
      var bSpecies = (bi + 1) % 3;
      drawCubicBranch([bx0, by0], bp1, bp2, [bx3, by3], bs, '1.0', bSpecies, bgOut);
    }

    for (var gy = 0; gy < gridRows; gy++) {
      for (var gx = 0; gx < gridCols; gx++) {
        if (cellCounts[gy * gridCols + gx] >= 3) continue;
        var tx = (gx + 0.5) * cellSize;
        var ty = (gy + 0.5) * cellSize;
        var fLeft = tx < W * 0.5;
        var fs = (gy * 31 + gx * 17) + 901;
        var fx0 = fLeft ? -5 : (W + 5);
        var fy0 = ty + (hash1(fs) - 0.5) * 44;
        var fx3 = Math.max(14, Math.min(W - 14, tx + (fLeft ? 28 : -28)));
        var fy3 = ty + (hash1(fs + 1) - 0.5) * 32;
        var fSwirl = (hash1(fs + 2) - 0.5) * 85;
        var fp1 = [fx0 + (fx3 - fx0) * 0.35, fy0 + fSwirl];
        var fp2 = [fx0 + (fx3 - fx0) * 0.72, fy3 - fSwirl * 0.78];
        var fSpecies = (gy + gx) % 3;
        drawCubicBranch([fx0, fy0], fp1, fp2, [fx3, fy3], fs, '0.95', fSpecies, bgOut);
      }
    }

    var markup = '<g fill="none" stroke="currentColor" stroke-linecap="round" stroke-linejoin="round">' +
      '<g opacity="0.42">' + bgOut.join('') + '</g>' +
      '<g>' + fgOut.join('') + '</g>' +
      '</g>';
    leafSvg.innerHTML = markup;
    if (markup.length < 450000) cacheSet(key, markup);
  }

  function renderAll() {
    renderWoodGrain();
    renderSidebarLeaves();
  }

  var resizeTimer = 0;
  function schedule() {
    clearTimeout(resizeTimer);
    resizeTimer = setTimeout(function() {
      if (window.requestIdleCallback) {
        window.requestIdleCallback(renderAll, { timeout: 400 });
      } else {
        renderAll();
      }
    }, 180);
  }

  renderAll();
  window.addEventListener('load', renderAll);
  window.addEventListener('resize', schedule, { passive: true });
  document.body.addEventListener('htmx:afterSettle', schedule);
  if (window.ResizeObserver) {
    var ro = new ResizeObserver(schedule);
    if (mainCol) ro.observe(mainCol);
    if (sidebar) ro.observe(sidebar);
  }
})();
