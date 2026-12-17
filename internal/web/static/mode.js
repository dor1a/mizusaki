// Light/dark toggle. Loaded in <head> without defer so a stored choice is
// applied before the first paint. With no stored choice the page follows the
// system setting, and picking the system's mode again clears the stored one.
(function () {
  "use strict";
  var KEY = "mizusaki-mode";
  var root = document.documentElement;
  // Scripts run: fields that only the page's scripts can show start hidden.
  root.classList.add("js");
  var media = window.matchMedia ? window.matchMedia("(prefers-color-scheme: dark)") : null;

  function stored() {
    try { return localStorage.getItem(KEY); } catch (e) { return null; }
  }
  function apply(mode) {
    if (mode === "light" || mode === "dark") root.setAttribute("data-mode", mode);
    else root.removeAttribute("data-mode");
  }
  function system() {
    return media && media.matches ? "dark" : "light";
  }
  function current() {
    return root.getAttribute("data-mode") || system();
  }

  apply(stored());

  // The language menu goes back to the address of now: the page's scripts
  // change it as panels open, after the server wrote the form. A notice has no
  // such scripts, and its own address may work only once.
  document.addEventListener("submit", function (e) {
    var form = e.target;
    if (!form.closest || !form.closest(".lang-menu") || document.querySelector("main.solo")) return;
    var back = form.querySelector('input[name="back"]');
    if (back) back.value = location.pathname + location.search;
  }, true);

  // The menu closes as menus do: with a click elsewhere or Escape.
  function closeMenu(keep) {
    var menu = document.getElementById("lang-menu");
    if (!menu || !menu.open || (keep && menu.contains(keep))) return false;
    menu.open = false;
    return true;
  }
  document.addEventListener("click", function (e) { closeMenu(e.target); });
  // This runs before the script of the panels, whose Escape waits its turn.
  document.addEventListener("keydown", function (e) { if (e.key === "Escape" && closeMenu(null)) e.stopImmediatePropagation(); });

  document.addEventListener("DOMContentLoaded", function () {
    var button = document.getElementById("mode-toggle");
    if (!button) return;
    function refresh() {
      var dark = current() === "dark";
      button.setAttribute("data-icon", dark ? "sun" : "moon");
      var d = document.body ? document.body.dataset : {};
      var label = dark ? d.light || "Switch to light mode" : d.dark || "Switch to dark mode";
      button.setAttribute("aria-label", label);
      button.setAttribute("title", label);
    }
    button.addEventListener("click", function () {
      var next = current() === "dark" ? "light" : "dark";
      var keep = next !== system();
      apply(keep ? next : null);
      try {
        if (keep) localStorage.setItem(KEY, next);
        else localStorage.removeItem(KEY);
      } catch (e) {}
      refresh();
    });
    if (media && media.addEventListener) media.addEventListener("change", refresh);
    button.hidden = false;
    refresh();
  });
})();
