// Live view of a job page (templates/job.html).
//
// Follows /jobs/<id>/events (Server-Sent Events): "line" events are
// appended to the log, "details" events replace the details section, "done"
// ends the stream. Every line event carries its end offset in log.txt as
// event id; after a lost connection (e.g. the manager is stopped by its own
// backup) the script reconnects with ?offset=<last id> and backoff, so no
// line is shown twice or missed. Before reconnecting it checks the job page
// and stops if the job is unknown (404) or the session has ended. Plain script, no build step; the HTML in
// the events is rendered and escaped by the server (html/template).
(function () {
	"use strict";

	var job = document.getElementById("job");
	if (!job || job.hasAttribute("data-final") || !window.EventSource) {
		return;
	}
	var url = job.getAttribute("data-events");
	var offset = job.getAttribute("data-offset") || "0";
	var log = document.getElementById("job-log");
	var live = document.getElementById("job-live");
	var delay = 1000;
	var done = false;
	var source = null;

	function status(text) {
		if (live) {
			live.textContent = text;
		}
	}

	function remember(e) {
		if (e.lastEventId) {
			offset = e.lastEventId;
		}
	}

	function connect() {
		source = new EventSource(url + "?offset=" + encodeURIComponent(offset));

		source.onopen = function () {
			delay = 1000;
			status("live");
		};

		source.addEventListener("line", function (e) {
			var atBottom = log.scrollTop + log.clientHeight >= log.scrollHeight - 8;
			log.insertAdjacentHTML("beforeend", e.data);
			remember(e);
			var empty = document.getElementById("job-log-empty");
			if (empty) {
				empty.remove();
			}
			if (atBottom) {
				log.scrollTop = log.scrollHeight;
			}
		});

		source.addEventListener("offset", remember);

		source.addEventListener("details", function (e) {
			var details = document.getElementById("job-details");
			if (details) {
				details.outerHTML = e.data;
			}
		});

		source.addEventListener("done", function () {
			done = true;
			source.close();
			status("");
		});

		// The browser's own reconnect gives up on HTTP errors (e.g. 502 from
		// a reverse proxy while the manager is down), so reconnect here.
		source.onerror = function () {
			source.close();
			if (done) {
				return;
			}
			status("connection lost, reconnecting…");
			window.setTimeout(retry, delay);
			delay = Math.min(delay * 2, 15000);
		};
	}

	// retry asks the job page first: there is no point in reconnecting to
	// a job that no longer exists or when the session has ended.
	function retry() {
		window.fetch(window.location.pathname, {credentials: "same-origin", redirect: "manual", cache: "no-store"})
			.then(function (resp) {
				if (resp.status === 404) {
					status("this job is not known (any more); reload the page");
				} else if (resp.type === "opaqueredirect" || resp.status === 401) {
					status("logged out; reload the page to log in again");
				} else if (resp.ok) {
					connect();
				} else {
					source.onerror(); // e.g. 502 while the manager is down
				}
			})
			.catch(function () {
				source.onerror(); // manager not reachable
			});
	}

	connect();
})();

// Container logs captured during the job (templates/job.html, issue #61):
// static lines, one div per line with data-c = container name. The
// container checkboxes, the text filter, line wrapping and the ANSI
// colors work like in the live log view (stacklog.js); the wrap/colors
// choice is remembered under the same localStorage keys, so both views
// behave the same. This runs for final jobs too, independent of the live
// stream above.
(function () {
	"use strict";

	var log = document.getElementById("job-container-log");
	if (!log) {
		return;
	}
	var boxes = document.getElementById("job-container-filters");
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

	(function () {
		var all = checkboxes();
		for (var i = 0; i < all.length; i++) {
			addColor(all[i]);
		}
		var lines = log.children;
		for (var j = 0; j < lines.length; j++) {
			colorLine(lines[j]);
			applyFilter(lines[j]);
		}
	})();

	boxes.addEventListener("change", function (e) {
		if (e.target.type === "checkbox") {
			setShown(e.target.value, e.target.checked);
		}
	});

	function setAll(shown) {
		var all = checkboxes();
		for (var i = 0; i < all.length; i++) {
			all[i].checked = shown;
			setShown(all[i].value, shown);
		}
	}
	document.getElementById("job-container-show-all").addEventListener("click", function () { setAll(true); });
	document.getElementById("job-container-hide-all").addEventListener("click", function () { setAll(false); });

	// Text filter: hides every line whose text does not contain the
	// filter (case-insensitive), combined with the container checkboxes.
	// Debounced so typing does not re-scan all lines on every keystroke.
	var filterInput = document.getElementById("job-container-filter");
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

	// Line wrapping. The choice is remembered in this browser only,
	// under the same key as the live log view; storage may be
	// unavailable (private mode), which is fine.
	var wrapKey = "stackbelay.logs.wrap";
	var wrap = document.getElementById("job-container-wrap");
	function setWrap(on) {
		wrap.checked = on;
		log.classList.toggle("nowrap", !on);
		try {
			window.localStorage.setItem(wrapKey, on ? "1" : "0");
		} catch (e) { /* not remembered */ }
	}
	try {
		if (window.localStorage.getItem(wrapKey) === "0") {
			setWrap(false);
		}
	} catch (e) { /* default: wrap */ }
	wrap.addEventListener("change", function () { setWrap(wrap.checked); });

	// ANSI colors of the applications (issue #29), like line wrapping:
	// remembered in this browser only.
	var colorsKey = "stackbelay.logs.colors";
	var colorsBox = document.getElementById("job-container-colors");
	function setColors(on) {
		colorsBox.checked = on;
		log.classList.toggle("nocolor", !on);
		try {
			window.localStorage.setItem(colorsKey, on ? "1" : "0");
		} catch (e) { /* not remembered */ }
	}
	try {
		if (window.localStorage.getItem(colorsKey) === "0") {
			setColors(false);
		}
	} catch (e) { /* default: colors */ }
	colorsBox.addEventListener("change", function () { setColors(colorsBox.checked); });
})();
