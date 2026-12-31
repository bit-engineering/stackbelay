// Shared log-view behavior of the job page's container log (joblog.js)
// and the stack/global live logs (stacklog.js): the container checkboxes
// with their colors, the text filter, line wrapping and the ANSI color
// toggle. The wrap/colors choice is remembered under the same
// localStorage keys in both views, so they behave the same.
//
// setup(opts) wires the elements named in opts and returns the helpers
// the page's own script needs for the lines it adds itself:
// applyFilter(line), colorLine(line), addColor(input), setShown(name, shown).
// opts names element ids: log, boxes, filter, wrap, colors, showAll,
// hideAll. opts.hideUnchecked hides the containers whose checkbox starts
// unchecked (the stack view opened for one container). opts.wrapToggle(on)
// replaces the default wrap layout change (toggling the "nowrap" class);
// the stack view passes one that keeps the scroll position.
// Plain script, no build step; include before the page's own script.
(function () {
	"use strict";

	var WRAP_KEY = "stackbelay.logs.wrap";
	var COLORS_KEY = "stackbelay.logs.colors";

	function setup(opts) {
		var log = document.getElementById(opts.log);
		var boxes = document.getElementById(opts.boxes);
		var hidden = {}; // container name -> true while its checkbox is off
		var filterText = ""; // lower-cased text filter; "" shows every line

		function applyFilter(line) {
			line.hidden = hidden[line.getAttribute("data-c")] === true ||
				(filterText !== "" && line.textContent.toLowerCase().indexOf(filterText) === -1);
		}

		function setShown(name, shown) {
			if (shown) {
				delete hidden[name];
			} else {
				hidden[name] = true;
			}
			var lines = log.children;
			for (var i = 0; i < lines.length; i++) {
				if (lines[i].getAttribute("data-c") === name) {
					applyFilter(lines[i]);
				}
			}
		}

		function checkboxes() {
			return boxes.querySelectorAll("input[type=checkbox]");
		}

		// Container colors: each container gets one of the classes cc0..cc7
		// (style.css), in the order of its checkbox; the checkbox shows a
		// swatch of the same color as a legend.
		var colorCount = 8;
		var colors = {}; // container name -> class
		function addColor(input) {
			var cls = "cc" + (Object.keys(colors).length % colorCount);
			colors[input.value] = cls;
			var swatch = document.createElement("span");
			swatch.className = "swatch " + cls;
			swatch.setAttribute("aria-hidden", "true");
			input.parentNode.insertBefore(swatch, input.nextSibling);
		}
		function colorLine(line) {
			var cls = colors[line.getAttribute("data-c")];
			if (cls) {
				line.classList.add("colored", cls);
			}
		}

		var all = checkboxes();
		for (var i = 0; i < all.length; i++) {
			addColor(all[i]);
			if (opts.hideUnchecked && !all[i].checked) {
				hidden[all[i].value] = true;
			}
		}

		boxes.addEventListener("change", function (e) {
			if (e.target.type === "checkbox") {
				setShown(e.target.value, e.target.checked);
			}
		});

		function setAll(shown) {
			var boxesAll = checkboxes();
			for (var i = 0; i < boxesAll.length; i++) {
				boxesAll[i].checked = shown;
				setShown(boxesAll[i].value, shown);
			}
		}
		document.getElementById(opts.showAll).addEventListener("click", function () { setAll(true); });
		document.getElementById(opts.hideAll).addEventListener("click", function () { setAll(false); });

		// Text filter: hides every line whose text does not contain the
		// filter (case-insensitive), combined with the container checkboxes.
		// Debounced so typing does not re-scan all lines on every keystroke.
		var filterInput = document.getElementById(opts.filter);
		var filterTimer = null;
		filterInput.addEventListener("input", function () {
			window.clearTimeout(filterTimer);
			filterTimer = window.setTimeout(function () {
				filterText = filterInput.value.trim().toLowerCase();
				var lines = log.children;
				for (var i = 0; i < lines.length; i++) {
					applyFilter(lines[i]);
				}
			}, 150);
		});

		// Line wrapping and ANSI colors of the applications: the choice is
		// remembered in this browser only; storage may be unavailable
		// (private mode), which is fine.
		function remembered(key, set) {
			try {
				if (window.localStorage.getItem(key) === "0") {
					set(false);
				}
			} catch (e) { /* default: on */ }
		}
		function persist(key, on) {
			try {
				window.localStorage.setItem(key, on ? "1" : "0");
			} catch (e) { /* not remembered */ }
		}

		var wrap = document.getElementById(opts.wrap);
		function setWrap(on) {
			wrap.checked = on;
			if (opts.wrapToggle) {
				opts.wrapToggle(on);
			} else {
				log.classList.toggle("nowrap", !on);
			}
			persist(WRAP_KEY, on);
		}
		remembered(WRAP_KEY, setWrap);
		wrap.addEventListener("change", function () { setWrap(wrap.checked); });

		var colorsBox = document.getElementById(opts.colors);
		function setColors(on) {
			colorsBox.checked = on;
			log.classList.toggle("nocolor", !on);
			persist(COLORS_KEY, on);
		}
		remembered(COLORS_KEY, setColors);
		colorsBox.addEventListener("change", function () { setColors(colorsBox.checked); });

		return {
			applyFilter: applyFilter,
			colorLine: colorLine,
			addColor: addColor,
			setShown: setShown
		};
	}

	window.LogView = { setup: setup };
})();
