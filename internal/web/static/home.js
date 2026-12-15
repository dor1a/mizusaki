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

  // A hidden tab asks nothing, and asks once when it is shown again.
  document.addEventListener("htmx:beforeRequest", function (e) {
    var to = e.detail && e.detail.target;
    if (document.hidden && (e.target.id === "apps" || (to && to.id === "apps"))) e.preventDefault();
  });
  document.addEventListener("visibilitychange", function () {
    if (!document.hidden && document.getElementById("apps")) htmx.trigger("#apps", "refresh");
  });
})();
