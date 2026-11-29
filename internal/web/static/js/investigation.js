// Live progress for a running investigation. Polls the owner-only JSON status
// endpoint and redraws the step list of the running question with
// textContent only (labels contain text from logs and from the model, so
// nothing here is ever parsed as HTML). When the investigation finishes the
// page reloads to show the analysis and evidence. Without JavaScript a
// <noscript> meta refresh reloads the page instead.
(function () {
  "use strict";
  var root = document.getElementById("workspace");
  if (!root) return;
  var url = root.getAttribute("data-status-url");
  if (!url || !window.fetch) return;

  var delay = 2000;
  var failures = 0;

  function render(turn) {
    var list = document.querySelector('[data-live-steps="' + turn.number + '"]');
    if (!list) return;
    while (list.firstChild) list.removeChild(list.firstChild);
    turn.steps.forEach(function (s) {
      var li = document.createElement("li");
      li.className = "step step-" + (s.state === "error" || s.state === "skipped" ? s.state : "ok");
      var n = document.createElement("span");
      n.className = "step-n";
      n.textContent = String(s.seq);
      li.appendChild(n);
      li.appendChild(document.createTextNode(" " + s.label));
      list.appendChild(li);
    });
    if (turn.steps.length > 0) {
      var empty = list.parentNode.querySelector("[data-no-steps]");
      if (empty) empty.parentNode.removeChild(empty);
    }
  }

  function poll() {
    fetch(url, { credentials: "same-origin", headers: { "Accept": "application/json" } })
      .then(function (r) {
        if (!r.ok) throw new Error("status " + r.status);
        return r.json();
      })
      .then(function (data) {
        failures = 0;
        if (!data.running) {
          window.location.reload();
          return;
        }
        (data.turns || []).forEach(function (t) {
          if (t.status === "running") render(t);
        });
        setTimeout(poll, delay);
      })
      .catch(function () {
        failures++;
        // Back off, then fall back to a full reload.
        if (failures >= 5) {
          window.location.reload();
          return;
        }
        setTimeout(poll, delay * (failures + 1));
      });
  }
  setTimeout(poll, delay);
})();
