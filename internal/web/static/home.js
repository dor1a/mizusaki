// home.js keeps the application list in step with its filters (R50, R51): a
// click on a value of a legend or on Needs a look sets the filter it stands
// for, and the list does not read again while its tab is hidden (R49). Each
// link also works as a plain link to the list it stands for.
(function () {
  "use strict";

  function plain(e) { return e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey; }

  document.addEventListener("click", function (e) {
    var form = document.getElementById("filters");
    if (!form || plain(e)) return;
    var a = e.target.closest("a[data-f], a[data-clear], #refresh-apps");
    if (!a) return;
    e.preventDefault();
    if (a.id === "refresh-apps") { htmx.trigger("#apps", "refresh"); return; }
    if (a.hasAttribute("data-clear")) {
      Array.prototype.forEach.call(form.elements, function (el) {
        if (el.name === "view") return;
        if (el.type === "checkbox") el.checked = false;
        else if (el.tagName === "SELECT" || el.type === "search") el.value = "";
      });
      form.dispatchEvent(new Event("change", { bubbles: true }));
      return;
    }
    var el = form.elements.namedItem(a.dataset.f);
    if (!el) return;
    if (el.type === "checkbox") el.checked = !el.checked;
    else el.value = el.value === a.dataset.v ? "" : a.dataset.v;
    el.dispatchEvent(new Event("change", { bubbles: true }));
  });

  // The address follows the filters, and so do the tab's title, the mark on
  // Applications in the sidebar and the link of Refresh apps.
  document.addEventListener("htmx:afterSettle", function (e) {
    var form = document.getElementById("filters");
    if (!form || e.target.id !== "apps") return;
    var host = form.elements.namedItem("host").value;
    document.title = (host ? host + " · " : "") + "mizusaki";
    var nav = document.querySelector('.side-nav a[href="/"]');
    if (nav) {
      if (host) nav.removeAttribute("aria-current");
      else nav.setAttribute("aria-current", "page");
    }
    var params = new URLSearchParams();
    new FormData(form).forEach(function (v, k) { if (v && !(k === "view" && v === "list")) params.append(k, v); });
    var q = params.toString(), refresh = document.getElementById("refresh-apps");
    if (refresh) refresh.setAttribute("href", q ? "/?" + q : "/");
  });

  // The map (R56). Where its boxes are is known only once they are laid out,
  // so the lines from Git to the hosts are drawn here, and again when the
  // map changes its size.
  var svgNS = "http://www.w3.org/2000/svg", mapSeen = null;
  var mapSize = new ResizeObserver(drawMap);

  function svgEl(name, attrs) {
    var el = document.createElementNS(svgNS, name);
    for (var k in attrs) el.setAttribute(k, attrs[k]);
    return el;
  }

  // A line that is there already only gets its new place, so it keeps moving.
  function drawMap() {
    var map = document.getElementById("map"), svg = map && map.querySelector(".map-links");
    if (!svg) return;
    var at = svg.getBoundingClientRect(), git = map.querySelector(".map-git").getBoundingClientRect();
    if (!at.width) return;
    var x1 = git.right - at.left, y1 = git.top + git.height / 2 - at.top;
    Array.prototype.forEach.call(map.querySelectorAll(".map-host"), function (host, i) {
      var to = host.getBoundingClientRect(), x2 = to.left - at.left, y2 = to.top + to.height / 2 - at.top;
      var mid = (x1 + x2) / 2, state = host.dataset.link, d = "M" + [x1, y1] + " C" + [mid, y1, mid, y2, x2, y2];
      var g = svg.children[i];
      if (g) {
        g.querySelector("path").setAttribute("d", d);
        if (g.querySelector("animateMotion")) g.querySelector("animateMotion").setAttribute("path", d);
        return;
      }
      g = svgEl("g", {});
      g.append(svgEl("path", { "class": "map-link m-" + state, d: d }));
      if (state !== "down" && state !== "none") {
        var rider = svgEl("circle", { "class": "map-rider m-" + state, r: 4.5 });
        rider.append(svgEl("animateMotion", { path: d, dur: state === "sync" ? "1.2s" : "2.8s", begin: i * 0.6 + "s", repeatCount: "indefinite" }));
        g.append(rider);
      }
      svg.append(g);
    });
  }

  // The map stays while only the age of its commit changed, so its lines do
  // not start over each time the list reads again.
  document.addEventListener("htmx:oobBeforeSwap", function (e) {
    var old = document.getElementById("map"), now = e.detail.fragment.querySelector("#map");
    if (!now || !old || !old.dataset.key || old.dataset.key !== now.dataset.key) return;
    e.detail.shouldSwap = false;
    var when = old.querySelector(".map-when"), next = now.querySelector(".map-when");
    if (when && next && when.textContent !== next.textContent) when.textContent = next.textContent;
  });
  document.addEventListener("htmx:afterSettle", function () {
    var map = document.getElementById("map");
    if (map === mapSeen) return;
    mapSize.disconnect();
    mapSeen = map;
    if (map) mapSize.observe(map);
  });

  // A hidden tab asks nothing, and asks once when it is shown again.
  document.addEventListener("htmx:beforeRequest", function (e) {
    var to = e.detail && e.detail.target;
    if (document.hidden && (e.target.id === "apps" || (to && to.id === "apps"))) e.preventDefault();
  });
  document.addEventListener("visibilitychange", function () {
    if (!document.hidden && document.getElementById("apps")) htmx.trigger("#apps", "refresh");
  });
})();
