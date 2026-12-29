// File tabs of the compose editor (issue #71): one tab per editable file
// (the main compose file, the .env), all textareas in one form, so one
// submit applies every changed file. Without JavaScript all panels stay
// visible and the form works as it is; the server checks everything.
//
// - Clicking a tab shows its panel and hides the others, and records the
//   active tab in the hidden "active_tab" field, so a re-render after an
//   error (conflict, validation) comes back to the same tab.
// - A tab whose text differs from the file on disk gets a dirty dot: the
//   server marks the tabs that differed when the page was rendered, and
//   typing compares against the text the page was rendered with
//   (textarea.defaultValue). The dot can stay after reverting exactly to
//   the on-disk text following an error; the apply itself always
//   re-compares on the server.
(function () {
	"use strict";

	var tabs = Array.prototype.slice.call(document.querySelectorAll("[data-file-tab]"));
	if (!tabs.length) {
		return;
	}
	var activeField = document.querySelector("[data-active-tab]");

	function panelOf(tab) {
		return document.getElementById(tab.getAttribute("aria-controls"));
	}

	function select(tab) {
		tabs.forEach(function (t) {
			var on = t === tab;
			t.setAttribute("aria-selected", on ? "true" : "false");
			var panel = panelOf(t);
			if (panel) {
				panel.hidden = !on;
			}
		});
		if (activeField) {
			activeField.value = tab.getAttribute("data-file-tab");
		}
	}

	function markDirty(tab, dirty) {
		tab.classList.toggle("dirty", dirty);
		var dot = tab.querySelector(".dirty-dot");
		if (dot) {
			dot.hidden = !dirty;
		}
	}

	tabs.forEach(function (tab) {
		// The server marks the tabs whose submitted text differed from
		// the file on disk when the page was rendered.
		var serverDirty = tab.classList.contains("dirty");
		tab.addEventListener("click", function () {
			select(tab);
		});
		var panel = panelOf(tab);
		var textarea = panel ? panel.querySelector("textarea") : null;
		if (textarea) {
			textarea.addEventListener("input", function () {
				markDirty(tab, serverDirty || textarea.value !== textarea.defaultValue);
			});
		}
	});

	// Show the active tab's panel and hide the others.
	var active = tabs.filter(function (t) {
		return t.getAttribute("aria-selected") === "true";
	})[0] || tabs[0];
	select(active);
})();
