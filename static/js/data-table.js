// Shared behavior for the canonical data table, used by
// both the Playlists and Missing Tracks tables so this logic exists once:
//
// - Right-click anywhere on a row opens that row's "⋯" menu: a popover
//   ([data-row-menu-trigger] points at it), or a v4 <details class="row-menu">.
// - A global helper, isRowActionTarget(), lets each page's row-click
//   handler (e.g. "expand this row's track preview") ignore clicks that
//   landed on an actual action/checkbox instead of the row background.
(function () {
  document.addEventListener("contextmenu", function (e) {
    var row = e.target.closest && e.target.closest("tr[data-row-menu]");
    if (!row || isRowActionTarget(e)) return;
    var trigger = row.querySelector("[data-row-menu-trigger]");
    var pop = trigger && document.getElementById(trigger.getAttribute("popovertarget"));
    if (pop && pop.showPopover) {
      e.preventDefault();
      try { pop.showPopover({ source: trigger }); } catch (err) { pop.showPopover(); }
      return;
    }
    var menu = row.querySelector("details.row-menu");
    if (!menu) return;
    e.preventDefault();
    menu.open = true;
  });

  // Sortable headers: the th[aria-sort] itself is the click target
  // (CONTRACT.md "Tables"). A data-sort-href header navigates; one carrying
  // hx-get is handled by htmx's own click trigger. Enter/Space do the same
  // for keyboard users. Clicks on a header's filter dropdown are ignored.
  document.addEventListener("click", function (e) {
    var th = e.target.closest && e.target.closest("th[data-sort-href]");
    if (th && !e.target.closest("details, button")) location.href = th.dataset.sortHref;
  });
  document.addEventListener("keydown", function (e) {
    if (e.key !== "Enter" && e.key !== " ") return;
    var th = e.target.matches && e.target.matches("th[aria-sort], th[data-sort-href], th[hx-get]") && e.target;
    if (th) { e.preventDefault(); th.click(); }
  });

  window.isRowActionTarget = function (evt) {
    return !!evt.target.closest(
      "a, button, input, select, details, summary, label"
    );
  };

  // Row click -> inline read-only preview: toggles the
  // "preview-row-<key>" row and loads url into it the first time it opens.
  // mainRow, when given, gets aria-expanded to match.
  window.toggleRowPreview = function (key, url, mainRow) {
    var row = document.getElementById("preview-row-" + key);
    if (!row) return;
    var opening = row.hidden;
    row.hidden = !opening;
    if (mainRow) mainRow.setAttribute("aria-expanded", opening);
    var content = document.getElementById("preview-row-" + key + "-content");
    if (opening && content && !content.dataset.loaded) {
      content.dataset.loaded = "loading";
      content.innerHTML = '<p class="text-muted"><span class="spinner" aria-hidden="true"></span> Loading\u2026</p>';
      htmx.ajax("GET", url, { target: content, swap: "innerHTML" });
    }
  };

  function clearFailedPreview(e) {
    var target = e.detail && e.detail.ctx && e.detail.ctx.target;
    if (target && target.dataset && target.dataset.loaded === "loading") {
      delete target.dataset.loaded;
      target.innerHTML = '<p class="text-muted">Could not load preview.</p>';
    }
  }
  document.addEventListener("htmx:response:error", clearFailedPreview);
  document.addEventListener("htmx:error", clearFailedPreview);

  // Per-table "select all" checkbox (class="select-all-in-table") - used by
  // the Missing Tracks page, which (unlike the single-table Playlists page)
  // can render several small per-playlist tables on one page, each needing
  // its own independent select-all rather than one shared to the whole
  // document.
  function directScopeMatches(scope, selector) {
    return Array.from(scope.querySelectorAll(selector)).filter(function (el) {
      return el.closest(".bulk-select-scope") === scope;
    });
  }

  function syncBulkBar(scope) {
    if (!scope) return;
    var checkedCount = directScopeMatches(scope, "input.row-select:checked").length;
    var bar = directScopeMatches(scope, "[data-bulk-bar]")[0];
    if (bar) bar.hidden = checkedCount === 0;
    // A .bulk-bar shows itself (CSS); the app writes its count.
    var count = directScopeMatches(scope, "[data-bulk-count]")[0];
    if (count) count.textContent = checkedCount + " selected";
  }

  document.addEventListener("change", function (e) {
    if (e.target.classList.contains("select-all-in-table")) {
      var table = e.target.closest("table");
      if (table) table.querySelectorAll("input.row-select").forEach(function (cb) {
        if (cb.closest("table") !== table) return;
        var tr = cb.closest("tr");
        if (tr && tr.style.display === "none") return;
        cb.checked = e.target.checked;
      });
    }
    // A scope's bulk-action bar ([data-bulk-bar]) only shows while at
    // least one of its rows is checked. Filter to elements whose closest
    // .bulk-select-scope is this scope so nested sub-tables do not leak.
    syncBulkBar(e.target.closest(".bulk-select-scope"));
  });

  document.addEventListener("htmx:after:swap", function (e) {
    var target = (e.detail && e.detail.ctx && e.detail.ctx.target) || e.target;
    if (!target || !target.closest) return;
    if (target.dataset && target.dataset.loaded === "loading") {
      target.dataset.loaded = "1";
    }
    var scope = target.closest(".bulk-select-scope");
    if (scope) syncBulkBar(scope);
    target.querySelectorAll(".bulk-select-scope").forEach(syncBulkBar);
  });

  // Live-filters a column-header filter popover's own option buttons by
  // typed text (class="th-filter-search") - generic, not tied to any one
  // column, so a future filter with a long option list (Collections'
  // Builder column is the first with enough options -
  // type + 4 providers - to actually need this) gets it for free just by
  // adding the input.
  document.addEventListener("input", function (e) {
    if (!e.target.classList.contains("th-filter-search")) return;
    var menu = e.target.closest(".th-filter-menu");
    if (!menu) return;
    var query = e.target.value.trim().toLowerCase();
    menu.querySelectorAll(".th-filter-option").forEach(function (opt) {
      opt.style.display = !query || opt.textContent.toLowerCase().includes(query) ? "" : "none";
    });
  });
})();
