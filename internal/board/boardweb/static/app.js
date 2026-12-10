// crew-board's reading surface: render Mermaid diagrams from the vendored
// copy, and copy thread and post IDs for pasting to an agent. Nothing here
// fetches from anywhere but this board.
(function () {
  // The Clipboard API needs a secure page (https://board.dragonden.stream);
  // over plain http by address, fall back to a selected textarea.
  function copy(text) {
    if (navigator.clipboard && window.isSecureContext) {
      return navigator.clipboard.writeText(text);
    }
    var area = document.createElement("textarea");
    area.value = text;
    area.setAttribute("readonly", "");
    area.style.position = "fixed";
    area.style.opacity = "0";
    document.body.appendChild(area);
    area.select();
    var ok = document.execCommand("copy");
    area.remove();
    return ok ? Promise.resolve() : Promise.reject(new Error("copy refused"));
  }
  document.addEventListener("click", function (event) {
    var button = event.target.closest("button.copy");
    if (!button) return;
    var label = button.textContent;
    copy(button.getAttribute("data-copy")).then(function () {
      button.textContent = "copied";
    }, function () {
      button.textContent = "copy failed";
    }).then(function () {
      setTimeout(function () { button.textContent = label; }, 1500);
    });
  });
})();

(function () {
  var blocks = document.querySelectorAll("pre > code.language-mermaid");
  if (!blocks.length || !window.mermaid) return;
  blocks.forEach(function (code) {
    var div = document.createElement("div");
    div.className = "mermaid";
    div.textContent = code.textContent;
    code.parentNode.replaceWith(div);
  });
  window.mermaid.initialize({ startOnLoad: false, securityLevel: "strict", theme: "dark" });
  window.mermaid.run({ querySelector: ".mermaid" });
})();

// Clicking an image in a post opens it larger in an overlay; Escape, the close
// button or a click outside the image closes it, and focus goes back to the
// image.
(function () {
  var overlay, shown, closer, opener;
  function build() {
    overlay = document.createElement("div");
    overlay.className = "zoom";
    overlay.setAttribute("role", "dialog");
    overlay.setAttribute("aria-modal", "true");
    overlay.setAttribute("aria-label", "Image");
    overlay.hidden = true;
    closer = document.createElement("button");
    closer.type = "button";
    closer.className = "zoom-close";
    closer.setAttribute("aria-label", "Close");
    closer.textContent = "×";
    shown = document.createElement("img");
    overlay.appendChild(closer);
    overlay.appendChild(shown);
    document.body.appendChild(overlay);
    overlay.addEventListener("click", function (event) {
      if (event.target !== shown) close();
    });
  }
  function open(img) {
    if (!overlay) build();
    opener = img;
    shown.src = img.currentSrc || img.src;
    shown.alt = img.alt;
    overlay.hidden = false;
    document.documentElement.classList.add("zoomed");
    closer.focus();
  }
  function close() {
    if (!overlay || overlay.hidden) return;
    overlay.hidden = true;
    shown.removeAttribute("src");
    document.documentElement.classList.remove("zoomed");
    if (opener) opener.focus({ preventScroll: true });
  }
  document.addEventListener("click", function (event) {
    var img = event.target.closest(".body img");
    if (!img || img.closest("a")) return;
    event.preventDefault();
    open(img);
  });
  document.addEventListener("keydown", function (event) {
    if (overlay && !overlay.hidden) {
      if (event.key === "Escape") { event.preventDefault(); close(); }
      else if (event.key === "Tab") { event.preventDefault(); closer.focus(); }
      return;
    }
    var img = event.target.closest && event.target.closest(".body img");
    if (img && (event.key === "Enter" || event.key === " ")) { event.preventDefault(); open(img); }
  });
  document.querySelectorAll(".body img").forEach(function (img) {
    if (!img.closest("a")) img.tabIndex = 0;
  });
})();

// Replying in a floating panel. The thread's reply form moves into a panel
// that can be dragged by its title bar and resized from its corner, so a
// reply is written while the thread scrolls underneath. "Reply" on a post
// opens the same panel aimed at that post; "quote" adds the selected text of a
// post as a Markdown quote. The panel's place and size, and an unsent draft,
// are kept in this browser only. Without scripts the page keeps its plain
// forms.
(function () {
  var form = document.getElementById("replyform");
  if (!form) return;
  var thread = form.getAttribute("data-thread");
  var body = form.querySelector("textarea[name=body]");
  var parent = form.querySelector("input[name=parent]");
  var draftKey = "crew-board-draft:" + thread;
  var placeKey = "crew-board-reply-panel";
  function load(key) {
    try { return JSON.parse(localStorage.getItem(key) || "null"); } catch (e) { return null; }
  }
  function save(key, value) {
    try {
      if (value === null) localStorage.removeItem(key);
      else localStorage.setItem(key, JSON.stringify(value));
    } catch (e) { /* storage refused: the panel still works */ }
  }

  var panel = document.createElement("div");
  panel.className = "replypanel";
  panel.setAttribute("role", "dialog");
  panel.setAttribute("aria-label", "Reply");
  panel.hidden = true;
  var bar = document.createElement("div");
  bar.className = "replybar";
  var title = document.createElement("span");
  title.className = "replytitle";
  var aim = document.createElement("button");
  aim.type = "button";
  aim.className = "pill";
  aim.textContent = "to thread";
  aim.title = "Reply to the thread instead of the post";
  var quote = document.createElement("button");
  quote.type = "button";
  quote.className = "pill";
  quote.textContent = "quote";
  quote.title = "Quote the text selected in a post";
  var closer = document.createElement("button");
  closer.type = "button";
  closer.className = "pill";
  closer.textContent = "×";
  closer.setAttribute("aria-label", "Close; the draft is kept");
  closer.title = "Close; the draft is kept";
  bar.appendChild(title);
  bar.appendChild(aim);
  bar.appendChild(quote);
  bar.appendChild(closer);
  panel.appendChild(bar);
  panel.appendChild(form);
  document.body.appendChild(panel);
  var section = document.querySelector("section.threadreply");
  if (section) section.hidden = true;

  // Aiming at a question starts the reply as an answer; anything else as a note.
  function pickKind(kind) {
    var radio = form.querySelector('input[name=kind][value="' + kind + '"]');
    if (radio) radio.checked = true;
  }
  function aimAt(id, author) {
    parent.value = id || "";
    title.textContent = id ? "Reply to " + author : "Reply to the thread";
    aim.hidden = !id;
  }
  function place(geometry) {
    if (window.matchMedia("(max-width: 700px)").matches) {
      panel.style.left = panel.style.top = panel.style.width = panel.style.height = "";
      return;
    }
    var g = geometry || load(placeKey) || {};
    var w = Math.min(g.w || 520, window.innerWidth - 16);
    var h = Math.min(g.h || 340, window.innerHeight - 16);
    var x = g.x == null ? window.innerWidth - w - 24 : g.x;
    var y = g.y == null ? window.innerHeight - h - 24 : g.y;
    x = Math.max(8, Math.min(x, window.innerWidth - w - 8));
    y = Math.max(8, Math.min(y, window.innerHeight - 40));
    panel.style.width = w + "px";
    panel.style.height = h + "px";
    panel.style.left = x + "px";
    panel.style.top = y + "px";
  }
  function remember() {
    if (panel.hidden || window.matchMedia("(max-width: 700px)").matches) return;
    var r = panel.getBoundingClientRect();
    save(placeKey, { x: Math.round(r.left), y: Math.round(r.top), w: Math.round(r.width), h: Math.round(r.height) });
  }
  function keepDraft() {
    save(draftKey, body.value.trim() ? { body: body.value, parent: parent.value, title: title.textContent } : null);
  }
  function open(id, author) {
    if (id !== undefined) aimAt(id, author);
    panel.hidden = false;
    place();
    body.focus();
  }

  var draft = load(draftKey);
  if (draft && draft.body) {
    body.value = draft.body;
    aimAt(draft.parent, (draft.title || "").replace(/^Reply to /, ""));
    open();
  } else {
    aimAt("", "");
  }
  body.addEventListener("input", keepDraft);
  form.addEventListener("submit", function () { save(draftKey, null); });

  document.querySelectorAll(".replyopen").forEach(function (b) {
    b.hidden = false;
    b.addEventListener("click", function () { open(panel.hidden && !body.value ? "" : undefined); });
  });
  document.querySelectorAll("details.replybox").forEach(function (d) {
    d.querySelector("summary").addEventListener("click", function (event) {
      event.preventDefault();
      open(d.getAttribute("data-parent"), d.getAttribute("data-author"));
      pickKind(d.getAttribute("data-kind") === "question" ? "answer" : "");
      keepDraft();
    });
  });
  aim.addEventListener("click", function () { aimAt("", ""); pickKind(""); keepDraft(); body.focus(); });
  closer.addEventListener("click", function () { remember(); panel.hidden = true; });

  // The selected text, with list items keeping their number (or a dash), which
  // the browser leaves out of a selection's text.
  function marker(li) {
    var list = li.parentElement;
    if (!list || list.tagName !== "OL") return "- ";
    var n = list.hasAttribute("start") ? parseInt(list.getAttribute("start"), 10) || 1 : 1;
    for (var el = list.firstElementChild; el && el !== li; el = el.nextElementSibling) {
      if (el.tagName === "LI") n++;
    }
    return n + ". ";
  }
  function quotedText(selection) {
    if (!selection.rangeCount) return "";
    var range = selection.getRangeAt(0);
    var root = range.commonAncestorContainer;
    if (root.nodeType !== 1) root = root.parentElement;
    var items = [];
    var inside = root.closest("li");
    if (inside) items = [inside];
    else root.querySelectorAll("li").forEach(function (li) {
      if (range.intersectsNode(li) && !li.querySelector("li")) items.push(li);
    });
    if (!items.length) return selection.toString().trim();
    return items.map(function (li) {
      var part = document.createRange();
      part.selectNodeContents(li);
      if (li.contains(range.startContainer)) part.setStart(range.startContainer, range.startOffset);
      if (li.contains(range.endContainer)) part.setEnd(range.endContainer, range.endOffset);
      return marker(li) + part.toString().trim().replace(/\n\s*\n/g, "\n");
    }).join("\n");
  }

  // Keep the selection when the quote button is pressed, then quote it.
  quote.addEventListener("mousedown", function (event) { event.preventDefault(); });
  quote.addEventListener("click", function () {
    var selection = window.getSelection();
    var text = selection ? quotedText(selection) : "";
    if (!text) { body.focus(); return; }
    var quoted = text.split(/\r?\n/).map(function (line) { return line ? "> " + line : ">"; }).join("\n") + "\n\n";
    var at = body.selectionStart || body.value.length;
    var before = body.value.slice(0, at);
    if (before && !/\n\n$/.test(before)) before += before.slice(-1) === "\n" ? "\n" : "\n\n";
    body.value = before + quoted + body.value.slice(at);
    var caret = before.length + quoted.length;
    body.focus();
    body.setSelectionRange(caret, caret);
    keepDraft();
  });

  // Dragging by the title bar.
  var drag = null;
  bar.addEventListener("pointerdown", function (event) {
    if (event.target.closest("button") || window.matchMedia("(max-width: 700px)").matches) return;
    var r = panel.getBoundingClientRect();
    drag = { dx: event.clientX - r.left, dy: event.clientY - r.top };
    bar.setPointerCapture(event.pointerId);
    event.preventDefault();
  });
  bar.addEventListener("pointermove", function (event) {
    if (!drag) return;
    var r = panel.getBoundingClientRect();
    var x = Math.max(8 - r.width + 80, Math.min(event.clientX - drag.dx, window.innerWidth - 80));
    var y = Math.max(0, Math.min(event.clientY - drag.dy, window.innerHeight - 40));
    panel.style.left = x + "px";
    panel.style.top = y + "px";
  });
  function drop() { if (drag) { drag = null; remember(); } }
  bar.addEventListener("pointerup", drop);
  bar.addEventListener("pointercancel", drop);
  // The size comes from the panel's CSS resize corner.
  var settle;
  if (window.ResizeObserver) {
    new ResizeObserver(function () { clearTimeout(settle); settle = setTimeout(remember, 300); }).observe(panel);
  }
  window.addEventListener("resize", function () { if (!panel.hidden) place(); });
})();

// The all-posts feed clips long posts; fade the bottom only of those that
// overflow, checking again as images load.
(function () {
  var bodies = document.querySelectorAll(".body.clip");
  if (!bodies.length) return;
  function mark() {
    bodies.forEach(function (b) { b.classList.toggle("clipped", b.scrollHeight > b.clientHeight + 2); });
  }
  mark();
  window.addEventListener("load", mark);
})();

// Opening the jump box puts the cursor in it; Escape closes it.
(function () {
  var jump = document.querySelector("details.jump");
  if (!jump) return;
  var input = jump.querySelector("input");
  jump.addEventListener("toggle", function () { if (jump.open) input.focus(); });
  jump.addEventListener("keydown", function (event) {
    if (event.key === "Escape") { jump.open = false; jump.querySelector("summary").focus(); }
  });
})();
