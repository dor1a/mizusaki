// tree.js draws an application's resource tree from the nodes that each load
// of its status puts in #tree-src, and opens the panel of a node. The tree
// stays where it is between loads: its place, zoom and folds are kept here.
(function () {
  "use strict";
  // 100% is the scale at which the whole tree fits the pane when it opens,
  // never above 1, and the zoom goes from there to twice that.
  var NW = 236, NH = 60, GX = 130, GY = 26, ZMIN = 1, ZMAX = 2, DUR = 420;
  var SVGNS = "http://www.w3.org/2000/svg";

  function $(sel, root) { return (root || document).querySelector(sel); }
  function clamp(v, lo, hi) { return Math.max(lo, Math.min(hi, v)); }
  function ease(t) { return t < 0.5 ? 4 * t * t * t : 1 - Math.pow(-2 * t + 2, 3) / 2; }

  function setParam(name, value) {
    var u = new URL(location.href);
    if (value) u.searchParams.set(name, value);
    else u.searchParams.delete(name);
    history.replaceState(history.state, "", u);
  }

  // words are the texts the scripts show, in the page's language (R54).
  var words = {};
  function readWords() {
    var d = document.body.dataset;
    words = { asking: d.asking || "Asking…", loading: d.loading || "Loading", close: d.close || "Close", fold: d.fold || "Fold", unfold: d.unfold || "Unfold" };
  }

  function start() {
    readWords();
    var box = $("#resources");
    if (!box) return;
    var pane = $("#tree-pane"), world = $("#tree-world"), edges = $("#tree-edges");
    var drawer = $("#drawer"), backdrop = $("#backdrop"), content = $("#drawer-content");
    var base = box.dataset.base;
    var nodes = new Map();
    var root = null, s = 1, unit = 1, tx = 24, ty = 24, animId = 0, hoverN = null, query = "", last = "";
    var placed = false, needCenter = false, needFit = false, down = null, dragged = false;

    // ---------- Nodes from the server ----------

    function sync() {
      var src = $("#tree-src");
      if (!src) return;
      if (src.innerHTML === last) { filter(query); return; }
      last = src.innerHTML;
      var items = Array.prototype.filter.call(src.children, function (e) { return e.dataset && e.dataset.key; });
      var seen = new Set(), shape = false;
      if (!items.length) {
        nodes.forEach(function (n) { n.el.remove(); if (n.edge) n.edge.remove(); });
        nodes.clear();
        root = null;
        hoverN = null;
        placed = false;
        filter(query);
        return;
      }
      items.forEach(function (e) {
        var key = e.dataset.key, n = nodes.get(key);
        seen.add(key);
        if (!n) {
          n = { key: key, folded: false, cur: null, el: document.createElement("div") };
          n.el.addEventListener("mouseenter", function () { if (!down) hover(n); });
          n.el.addEventListener("mouseleave", function () { if (!down) hover(null); });
          nodes.set(key, n);
          world.appendChild(n.el);
          shape = true;
        }
        var parent = e.dataset.parent || "";
        if (n.parentKey !== parent) shape = true;
        n.parentKey = parent;
        n.name = e.dataset.name || "";
        n.cls = e.className;
        n.html = e.innerHTML;
        n.title = e.title;
      });
      nodes.forEach(function (n, key) {
        if (seen.has(key)) return;
        n.el.remove();
        if (n.edge) n.edge.remove();
        nodes.delete(key);
        if (hoverN === n) hoverN = null;
        shape = true;
      });
      // Children in the order the server gave them.
      nodes.forEach(function (n) { n.children = []; n.parent = null; });
      items.forEach(function (e) {
        var n = nodes.get(e.dataset.key), p = nodes.get(n.parentKey);
        if (p && p !== n) { n.parent = p; p.children.push(n); }
      });
      root = nodes.get("app") || nodes.get(items[0].dataset.key);
      nodes.forEach(function (n) {
        if (n.parent && !n.edge) { n.edge = document.createElementNS(SVGNS, "path"); edges.appendChild(n.edge); }
        if (!n.parent && n.edge) { n.edge.remove(); n.edge = null; }
        if (n.children.length && !n.fold) { n.fold = document.createElement("button"); n.fold.type = "button"; n.fold.className = "fold"; }
        n.depth = 0;
        for (var p = n.parent; p && n.depth < 16; p = p.parent) n.depth++;
      });
      query = $("#tree-q").value.trim().toLowerCase();
      nodes.forEach(paint);
      if (!placed) {
        layout();
        fit();
        animate(true);
        placed = true;
      } else if (shape) {
        var x = root.tx, y = root.ty;
        layout();
        if (x !== undefined) keep(root, x, y);
        animate(false);
        apply();
      } else {
        draw();
      }
      filter(query);
      if (hoverN) hover(hoverN);
      pick(current);
    }

    function paint(n) {
      var kept = ["hl", "hdim", "fdim", "match", "picked"].filter(function (c) { return n.el.classList.contains(c); });
      n.el.className = n.cls + (kept.length ? " " + kept.join(" ") : "");
      n.el.dataset.key = n.key;
      n.el.title = n.title;
      if (n.shown !== n.html) { n.el.innerHTML = n.html; n.shown = n.html; }
      if (n.fold) {
        var kids = n.children.length;
        n.fold.textContent = folded(n) ? "+" + kids : "−";
        n.fold.title = folded(n) ? words.unfold : words.fold;
        n.fold.setAttribute("aria-label", n.fold.title);
        n.fold.hidden = kids === 0;
        if (n.fold.parentNode !== n.el) n.el.appendChild(n.fold);
      }
    }

    // ---------- Layout and motion ----------

    // While a search is on, a fold with a match under it stays open; the
    // folds themselves are kept for when the search ends.
    function hit(n) { return !!query && n.name.toLowerCase().indexOf(query) >= 0; }
    function holds(n) { return n.children.some(function (k) { return hit(k) || holds(k); }); }
    function folded(n) { return n.folded && !(query && holds(n)); }
    function visible(n) {
      for (var p = n.parent; p; p = p.parent) if (folded(p)) return false;
      return true;
    }
    function layout() {
      if (!root) return;
      var y = 0;
      (function walk(n) {
        n.tx = n.depth * (NW + GX);
        n.to = 1;
        var kids = folded(n) ? [] : n.children;
        if (!kids.length) { n.ty = y; y += NH + GY; return; }
        kids.forEach(walk);
        n.ty = (kids[0].ty + kids[kids.length - 1].ty) / 2;
      })(root);
      nodes.forEach(function (n) {
        if (visible(n)) return;
        var p = n.parent;
        while (p.parent && !visible(p)) p = p.parent;
        n.tx = p.tx; n.ty = p.ty; n.to = 0;
      });
    }
    // keep moves the whole layout so that node n stays where it was.
    function keep(n, x, y) {
      var dx = x - n.tx, dy = y - n.ty;
      nodes.forEach(function (m) { m.tx += dx; m.ty += dy; });
    }
    function animate(grow) {
      cancelAnimationFrame(animId);
      var t0 = performance.now();
      nodes.forEach(function (n) {
        if (grow) {
          var p = n.parent;
          n.from = p ? { x: p.tx, y: p.ty, o: 0 } : { x: n.tx, y: n.ty, o: 0 };
          n.delay = n.depth * 110;
        } else {
          n.from = n.cur ? { x: n.cur.x, y: n.cur.y, o: n.cur.o } : { x: n.tx, y: n.ty, o: 0 };
          n.delay = 0;
        }
        if (!n.cur) n.cur = { x: n.from.x, y: n.from.y, o: n.from.o };
      });
      draw();
      function frame(now) {
        var busy = false;
        nodes.forEach(function (n) {
          var t = clamp((now - t0 - n.delay) / DUR, 0, 1);
          if (t < 1) busy = true;
          var e = ease(t);
          n.cur.x = n.from.x + (n.tx - n.from.x) * e;
          n.cur.y = n.from.y + (n.ty - n.from.y) * e;
          n.cur.o = n.from.o + (n.to - n.from.o) * e;
        });
        draw();
        if (busy) animId = requestAnimationFrame(frame);
      }
      animId = requestAnimationFrame(frame);
    }
    function draw() {
      nodes.forEach(function (n) {
        var c = n.cur;
        if (!c) return;
        n.el.style.transform = "translate(" + c.x + "px," + c.y + "px)";
        n.el.style.opacity = c.o;
        n.el.style.visibility = c.o < 0.02 ? "hidden" : "visible";
        if (n.edge && n.parent && n.parent.cur) {
          var p = n.parent.cur;
          var x1 = p.x + NW, y1 = p.y + NH / 2, x2 = c.x, y2 = c.y + NH / 2, mx = (x1 + x2) / 2;
          n.edge.setAttribute("d", "M" + x1 + "," + y1 + " C" + mx + "," + y1 + " " + mx + "," + y2 + " " + x2 + "," + y2);
          n.edge.style.opacity = Math.min(c.o, p.o);
        }
      });
    }

    // ---------- Pan and zoom ----------

    // inside keeps the tree in the pane, so a drag or a zoom cannot lose it:
    // a tree that fits stays whole within 24px of the edges, and a bigger one
    // never lets an edge in past them, so the pane is never left empty.
    function inside(t, a, len, view) {
      if (len + 48 <= view) return clamp(t, 24 - a, view - 24 - a - len);
      return clamp(t, view - 24 - a - len, 24 - a);
    }
    // The world moves by (tx, ty) and scales by s; the dot grid follows.
    function apply() {
      var W = pane.clientWidth, H = pane.clientHeight, b = root ? bbox() : null;
      if (W && H && b && isFinite(b.x0)) {
        tx = inside(tx, b.x0 * s, b.w * s, W);
        ty = inside(ty, b.y0 * s, b.h * s, H);
      }
      world.style.transform = "translate(" + tx + "px," + ty + "px) scale(" + s + ")";
      pane.style.backgroundSize = 20 * s + "px " + 20 * s + "px";
      pane.style.backgroundPosition = tx + "px " + ty + "px";
      var pct = $("#zoom-pct");
      if (pct) pct.textContent = Math.round(s / unit * 100) + "%";
    }
    function zoomAt(ns, cx, cy) {
      ns = clamp(ns, unit * ZMIN, unit * ZMAX);
      tx = cx - (cx - tx) * (ns / s);
      ty = cy - (cy - ty) * (ns / s);
      s = ns;
      apply();
    }
    function bbox() {
      var x0 = Infinity, y0 = Infinity, x1 = -Infinity, y1 = -Infinity;
      nodes.forEach(function (n) {
        if (!n.to) return;
        x0 = Math.min(x0, n.tx); y0 = Math.min(y0, n.ty);
        x1 = Math.max(x1, n.tx + NW + 12); y1 = Math.max(y1, n.ty + NH);
      });
      return { x0: x0, y0: y0, w: x1 - x0, h: y1 - y0 };
    }
    // center puts a tree that fits in the middle. A wider one starts at the
    // left, and a taller one has its root at the middle of the height.
    function center() {
      var W = pane.clientWidth, H = pane.clientHeight;
      if (!W || !root) { needCenter = true; return; }
      needCenter = false;
      var b = bbox();
      tx = b.w * s + 48 > W ? 24 - b.x0 * s : (W - b.w * s) / 2 - b.x0 * s;
      ty = b.h * s + 48 > H ? H / 2 - (root.ty + NH / 2) * s : (H - b.h * s) / 2 - b.y0 * s;
      apply();
    }
    // whole is the scale at which all of the tree shows in the pane, however
    // big it is.
    function whole() {
      var b = bbox();
      var f = b.w > 0 && b.h > 0 ? Math.min((pane.clientWidth - 48) / b.w, (pane.clientHeight - 48) / b.h, 1) : 1;
      return f > 0 ? f : 1;
    }
    // fit makes the scale at which the whole tree fits the pane its 100%, and
    // centers the tree at it. A hidden pane waits until it shows.
    function fit() {
      if (!pane.clientWidth || !root) { needFit = true; return; }
      needFit = false;
      s = unit = whole();
      center();
    }

    // The grip under the pane sets its height, and the browser keeps it for
    // every application. A tree shown at 100% fits the new height, and one
    // zoomed in keeps its scale as far as the zoom goes. null is the usual
    // height.
    var grip = $("#tree-grip"), HKEY = "mizusaki-tree-height", HMIN = 240, HMAX = 3000, pull = null;
    // zoomed is the scale to keep, 0 for a tree at 100%. A pull keeps the one
    // it started with, however far the zoom let it go on the way.
    function zoomed() { return Math.abs(s - unit) < 1e-6 ? 0 : s; }
    function setHeight(h, write, scale) {
      if (scale === undefined) scale = zoomed();
      if (h !== null) h = clamp(Math.round(h), HMIN, HMAX);
      pane.style.minHeight = h ? "0" : "";
      pane.style.height = h ? h + "px" : "";
      if (root && pane.clientWidth) {
        if (!scale) fit();
        else { unit = whole(); zoomAt(scale, pane.clientWidth / 2, pane.clientHeight / 2); }
      }
      if (!write) return;
      try {
        if (h) localStorage.setItem(HKEY, h);
        else localStorage.removeItem(HKEY);
      } catch (err) { /* it is set for this page alone */ }
    }
    function endPull(e) {
      if (!pull || e.pointerId !== pull.id) return;
      var was = pull;
      pull = null;
      grip.classList.remove("on");
      if (was.moved) setHeight(pane.offsetHeight, true, was.scale);
    }
    grip.addEventListener("pointerdown", function (e) {
      if (pull || e.button !== 0) return;
      e.preventDefault();
      pull = { y: e.pageY, h: pane.offsetHeight, id: e.pointerId, scale: zoomed(), moved: false };
      grip.classList.add("on");
      try { grip.setPointerCapture(e.pointerId); } catch (err) { /* not captured */ }
    });
    grip.addEventListener("pointermove", function (e) {
      if (!pull || e.pointerId !== pull.id) return;
      if (e.pageY !== pull.y) pull.moved = true;
      if (pull.moved) setHeight(pull.h + e.pageY - pull.y, false, pull.scale);
    });
    ["pointerup", "pointercancel", "lostpointercapture"].forEach(function (type) { grip.addEventListener(type, endPull); });
    grip.addEventListener("dblclick", function () { setHeight(null, true); });
    grip.addEventListener("keydown", function (e) {
      var by = { ArrowUp: -40, ArrowDown: 40 }[e.key];
      if (!by) return;
      e.preventDefault();
      setHeight(pane.offsetHeight + by, true);
    });
    try { setHeight(parseInt(localStorage.getItem(HKEY), 10) || null); } catch (err) { /* the usual height */ }

    // Past 4px a press is a drag, and the click that ends it does nothing.
    pane.addEventListener("pointerdown", function (e) {
      if (e.button !== 0) return;
      down = { x: e.clientX, y: e.clientY, tx: tx, ty: ty, id: e.pointerId, moving: false };
    });
    pane.addEventListener("pointermove", function (e) {
      if (!down || e.pointerId !== down.id) return;
      var dx = e.clientX - down.x, dy = e.clientY - down.y;
      if (!down.moving && Math.hypot(dx, dy) > 4) {
        down.moving = true;
        pane.classList.add("dragging");
        try { pane.setPointerCapture(e.pointerId); } catch (err) { /* not captured */ }
      }
      if (down.moving) { tx = down.tx + dx; ty = down.ty + dy; apply(); }
    });
    function endDrag() {
      if (!down) return;
      if (down.moving) { dragged = true; setTimeout(function () { dragged = false; }, 0); }
      down = null;
      pane.classList.remove("dragging");
    }
    pane.addEventListener("pointerup", endDrag);
    pane.addEventListener("pointercancel", endDrag);
    pane.addEventListener("click", function (e) { if (dragged) { e.stopPropagation(); e.preventDefault(); } }, true);
    pane.addEventListener("wheel", function (e) {
      e.preventDefault();
      var r = pane.getBoundingClientRect();
      var dy = e.deltaMode === 1 ? e.deltaY * 16 : e.deltaY;
      zoomAt(s * Math.exp(-dy * (e.ctrlKey ? 0.01 : 0.0015)), e.clientX - r.left, e.clientY - r.top);
    }, { passive: false });

    world.addEventListener("click", function (e) {
      var el = e.target.closest(".node");
      var n = el && nodes.get(el.dataset.key);
      if (!n) return;
      if (e.target.closest(".fold")) { toggle(n); return; }
      open(n.key);
    });

    // ---------- Folds, hover and the filter ----------

    function toggle(n) {
      var x = n.tx, y = n.ty;
      n.folded = !folded(n);
      layout();
      keep(n, x, y);
      nodes.forEach(paint);
      animate(false);
      apply();
      hover(null);
    }
    function foldAll(fold) {
      if (!root) return;
      var x = root.tx, y = root.ty;
      nodes.forEach(function (n) { if (n.children.length) n.folded = fold && n !== root; });
      layout();
      keep(root, x, y);
      nodes.forEach(paint);
      animate(false);
      apply();
    }
    // hover lights the branch of n: its ancestors and descendants stay, the
    // rest dims.
    function hover(n) {
      hoverN = n;
      var on = new Set();
      if (n) {
        for (var p = n; p; p = p.parent) on.add(p);
        (function walk(m) { m.children.forEach(function (k) { on.add(k); walk(k); }); })(n);
      }
      nodes.forEach(function (m) {
        m.el.classList.toggle("hdim", !!n && !on.has(m));
        m.el.classList.toggle("hl", !!n && on.has(m) && m !== n);
        if (m.edge) {
          var lit = !!n && on.has(m) && on.has(m.parent);
          m.edge.classList.toggle("hl", lit);
          m.edge.classList.toggle("dim", !!n && !lit);
        }
      });
    }
    // filter lights the nodes whose names have q and dims the rest. With
    // relayout, the tree moves to open or close the folds the search holds.
    function filter(q, relayout) {
      query = q.trim().toLowerCase();
      nodes.forEach(function (m) {
        m.el.classList.toggle("match", hit(m));
        m.el.classList.toggle("fdim", !!query && !hit(m));
      });
      if (relayout && root) {
        var x = root.tx, y = root.ty;
        layout();
        keep(root, x, y);
        nodes.forEach(paint);
        animate(false);
        apply();
      }
      Array.prototype.forEach.call(document.querySelectorAll("#svc-list tr[data-name]"), function (tr) {
        tr.hidden = !!query && tr.dataset.name.toLowerCase().indexOf(query) < 0;
      });
    }

    // ---------- Views and tools ----------

    function setView(view, write) {
      box.dataset.view = view;
      Array.prototype.forEach.call(box.querySelectorAll("button[data-view]"), function (b) {
        b.classList.toggle("on", b.dataset.view === view);
      });
      if (write !== false) setParam("view", view === "list" ? "list" : "");
      if (view === "tree" && needFit) fit();
      else if (view === "tree" && needCenter) center();
    }
    box.addEventListener("click", function (e) {
      var v = e.target.closest("button[data-view]");
      if (v) { setView(v.dataset.view); return; }
      var link = e.target.closest("[data-node]");
      if (link) { e.preventDefault(); open(link.dataset.node); return; }
      var act = e.target.closest("[data-act]");
      if (!act) return;
      var cx = pane.clientWidth / 2, cy = pane.clientHeight / 2;
      switch (act.dataset.act) {
        case "center": center(); break;
        case "zoom-in": zoomAt(s * 1.2, cx, cy); break;
        case "zoom-out": zoomAt(s / 1.2, cx, cy); break;
        case "zoom-reset": zoomAt(unit, cx, cy); break;
        case "fold-all": foldAll(true); break;
        case "unfold-all": foldAll(false); break;
      }
    });
    $("#tree-q").addEventListener("input", function (e) { filter(e.target.value, true); });

    // ---------- The panel of a node ----------

    var current = "", tab = "Summary", subtab = "Live", timer = 0, period = 0, closing = 0, scroll = 0, seq = 0, wanted = "", asking = false, rolls = [];
    // opened counts the times a panel was opened or closed, and posted the
    // forms the panel posted.
    var opened = 0, posted = 0;
    function nodeURL(key, n) { return base + "/node?key=" + encodeURIComponent(key) + "&r=" + n; }
    // A request for a panel, as load sends it; the Sync panel's form posts
    // others to the same place.
    function isNodeGet(cfg) { return !!cfg && cfg.verb === "get" && !!cfg.path && cfg.path.indexOf(base + "/node?") === 0; }
    // every refreshes the panel open every ms, or never for 0: the Sync panel
    // keeps what was ticked, and Sync status asks each second while it runs.
    function every(ms) {
      if (ms === period) return;
      period = ms;
      clearInterval(timer);
      timer = ms > 0 ? setInterval(load, ms) : 0;
    }
    function pick(key) {
      nodes.forEach(function (n) { n.el.classList.toggle("picked", n.key === key); });
    }
    // load asks for the panel of the node open. Only the answer to the newest
    // request is shown: one to an earlier request, or to another node, is
    // dropped when it comes late.
    // A refresh waits while a request is out, so an answer slower than the
    // refresh is still shown; opening a node asks again at once.
    function load(again) {
      if (!current || !window.htmx || asking && !again) return;
      asking = true;
      wanted = nodeURL(current, ++seq);
      htmx.ajax("GET", wanted, { target: "#drawer-content", swap: "innerHTML" });
    }
    // waiting shows the name of a node whose panel is on its way, in place of
    // another node's.
    function waiting(key) {
      var n = nodes.get(key);
      content.innerHTML = '<div class="drawer-head"><div class="head-text"><div class="kindlabel"></div><h2></h2></div>' +
        '<button type="button" class="icon-btn" data-act="close"><svg viewBox="0 0 24 24" aria-hidden="true"><path d="M6 6l12 12M18 6 6 18"/></svg></button></div>' +
        '<div class="drawer-body"><p class="muted">Asking…</p></div>';
      $(".kindlabel", content).textContent = words.loading;
      $(".drawer-body p", content).textContent = words.asking;
      var x = $('[data-act="close"]', content);
      x.title = words.close;
      x.setAttribute("aria-label", words.close);
      $("h2", content).textContent = n ? n.name : key;
    }
    // open slides the panel in from the right only when it was closed;
    // another node's swaps what it shows in place.
    function open(key, write) {
      var was = drawer.classList.contains("open");
      if (key !== current || !was) { tab = "Summary"; scroll = 0; waiting(key); opened++; }
      current = key;
      if (write !== false) setParam("node", key);
      clearTimeout(closing);
      drawer.hidden = false;
      backdrop.hidden = false;
      load(true);
      if (!was) {
        void drawer.offsetWidth;
        drawer.classList.add("open");
        backdrop.classList.add("open");
      }
      period = -1;
      every(10000);
      pick(key);
    }
    function close() {
      if (!current) return;
      opened++;
      current = "";
      wanted = "";
      asking = false;
      setParam("node", "");
      clearInterval(timer);
      period = 0;
      drawer.classList.remove("open");
      backdrop.classList.remove("open");
      clearTimeout(closing);
      closing = setTimeout(function () { drawer.hidden = true; backdrop.hidden = true; content.innerHTML = ""; }, 280);
      pick("");
    }
    function showTab(name) {
      var buttons = content.querySelectorAll("[data-tab]");
      if (!Array.prototype.some.call(buttons, function (b) { return b.dataset.tab === name; })) name = "Summary";
      tab = name;
      Array.prototype.forEach.call(buttons, function (b) { b.classList.toggle("on", b.dataset.tab === name); });
      Array.prototype.forEach.call(content.querySelectorAll("[data-pane]"), function (p) { p.hidden = p.dataset.pane !== name; });
    }
    // showSub shows one of Live, Diff and Desired under a service's summary.
    function showSub(name) {
      var buttons = content.querySelectorAll("[data-subtab]");
      if (!buttons.length) return;
      if (!Array.prototype.some.call(buttons, function (b) { return b.dataset.subtab === name; })) name = buttons[0].dataset.subtab;
      subtab = name;
      Array.prototype.forEach.call(buttons, function (b) { b.classList.toggle("on", b.dataset.subtab === name); });
      Array.prototype.forEach.call(content.querySelectorAll("[data-subpane]"), function (p) { p.hidden = p.dataset.subpane !== name; });
    }
    // pickServices ticks the services of the Sync panel: all, those out of
    // sync, or none.
    function pickServices(how) {
      Array.prototype.forEach.call(content.querySelectorAll('input[name="services"]'), function (b) {
        b.checked = how === "all" || how === "out" && b.dataset.out === "1";
      });
    }
    // copy puts the text of the element a button names on the clipboard, or
    // selects it where the browser does not let a page write there.
    function copy(btn) {
      var src = document.getElementById(btn.dataset.copy);
      if (!src) return;
      var select = function () {
        var range = document.createRange();
        range.selectNodeContents(src);
        var sel = window.getSelection();
        sel.removeAllRanges();
        sel.addRange(range);
      };
      if (!navigator.clipboard || !window.isSecureContext) { select(); return; }
      navigator.clipboard.writeText(src.textContent).then(function () {
        var was = btn.textContent;
        btn.textContent = btn.dataset.copied || was;
        setTimeout(function () { btn.textContent = was; }, 1500);
      }, select);
    }
    content.addEventListener("click", function (e) {
      var t = e.target.closest("[data-tab]");
      if (t) { scroll = 0; showTab(t.dataset.tab); return; }
      var sub = e.target.closest("[data-subtab]");
      if (sub) { showSub(sub.dataset.subtab); return; }
      var pk = e.target.closest("[data-pick]");
      if (pk) { e.preventDefault(); pickServices(pk.dataset.pick); return; }
      var cp = e.target.closest("[data-copy]");
      if (cp) { e.preventDefault(); copy(cp); return; }
      var link = e.target.closest("[data-node]");
      if (link) { e.preventDefault(); open(link.dataset.node); return; }
      if (e.target.closest('[data-act="close"]')) close();
    });
    backdrop.addEventListener("click", close);
    // Sync and Sync status in the toolbar open their panels.
    var statusBox = $("#app-status");
    if (statusBox) statusBox.addEventListener("click", function (e) {
      var b = e.target.closest("[data-node]");
      if (b) { e.preventDefault(); open(b.dataset.node); }
      // The box asks, not the button: the next answer takes the button away,
      // and with it what it still waits to ask.
      if (e.target.closest("[data-refresh]")) htmx.trigger(statusBox, "refresh");
    });
    // An answer on its way is from before the sync, so it is not shown. This
    // runs before the box asks again for the same event.
    document.addEventListener("synced", function () { if (statusBox) htmx.trigger(statusBox, "htmx:abort"); }, true);
    // What asked can be gone by the time its answer says so: a panel closed, a
    // button replaced. Its event then never reaches the page.
    document.body.addEventListener("htmx:beforeRequest", function (e) {
      var xhr = e.detail.xhr, from = e.detail.elt;
      if (xhr && e.detail.requestConfig.verb !== "get") xhr.addEventListener("load", function () {
        var says = xhr.getResponseHeader("HX-Trigger");
        if (says && says.indexOf("synced") >= 0 && !document.contains(from)) htmx.trigger(document.body, "synced");
      });
    });
    // A sync that started opens Sync status.
    document.body.addEventListener("mizusaki-open", function (e) {
      if (e.detail && e.detail.value) open(e.detail.value);
    });
    document.addEventListener("keydown", function (e) { if (e.key === "Escape" && current) close(); });

    // A form the panel posts makes the answers to earlier requests late. Its
    // own answer is for the panel as it was opened when it was posted, and
    // only the answer to the newest form is shown.
    document.body.addEventListener("htmx:beforeRequest", function (e) {
      if (e.detail.target === content && !isNodeGet(e.detail.requestConfig)) {
        wanted = "";
        asking = false;
        if (e.detail.xhr) e.detail.xhr.mizusakiForm = { node: current, opened: opened, posted: ++posted };
      }
    });
    document.body.addEventListener("htmx:beforeSwap", function (e) {
      if (e.detail.target !== content) return;
      var cfg = e.detail.requestConfig;
      if (!current) { e.detail.shouldSwap = false; return; }
      if (isNodeGet(cfg)) {
        // An answer for a node no longer open is dropped.
        if (cfg.path !== wanted) { e.detail.shouldSwap = false; return; }
        asking = false;
        var body = $(".drawer-body", content);
        scroll = body ? body.scrollTop : 0;
        // A rollback command someone opened stays open as History refreshes.
        rolls = Array.prototype.map.call(content.querySelectorAll("details.hist-roll[open]"), function (d) { return d.dataset.run; });
      } else {
        // An answer to a form of a panel no longer open is dropped too.
        var form = e.detail.xhr && e.detail.xhr.mizusakiForm;
        if (!form || form.node !== current || form.opened !== opened || form.posted !== posted) { e.detail.shouldSwap = false; return; }
        scroll = 0;
        rolls = [];
      }
    });
    // A request that failed lets the next refresh ask again.
    document.body.addEventListener("htmx:afterRequest", function (e) {
      if (e.detail.target === content && e.detail.requestConfig && e.detail.requestConfig.path === wanted && !e.detail.successful) asking = false;
    });
    document.body.addEventListener("htmx:afterSwap", function (e) {
      if (e.detail.target !== content) return;
      showTab(tab);
      showSub(subtab);
      Array.prototype.forEach.call(content.querySelectorAll("details.hist-roll"), function (d) {
        if (rolls.indexOf(d.dataset.run) >= 0) d.open = true;
      });
      var body = $(".drawer-body", content);
      if (body) body.scrollTop = scroll;
      var poll = $("[data-poll]", content);
      every(poll ? parseInt(poll.dataset.poll, 10) || 0 : 10000);
    });
    document.body.addEventListener("htmx:oobAfterSwap", sync);
    document.body.addEventListener("htmx:afterSettle", sync);

    var params = new URL(location.href).searchParams;
    if (params.get("view") === "list") setView("list", false);
    if (params.get("node")) open(params.get("node"), false);
    apply();
    // A pane that changes size with the window keeps the tree inside it, and
    // all of it at 100%.
    if (window.ResizeObserver) new ResizeObserver(function () {
      if (root && zoomed()) apply();
      else if (root && !needFit) fit();
      if (pane.offsetHeight) grip.setAttribute("aria-valuenow", pane.offsetHeight);
    }).observe(pane);
  }

  if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", start);
  else start();
})();
