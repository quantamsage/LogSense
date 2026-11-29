// Draws the dashboard charts from server-built JSON. The server sends only
// labels, non-negative counts and explorer links; nothing here evaluates data
// as code or HTML. Every value is also in a table on the page.
(function () {
  "use strict";
  if (typeof Chart === "undefined") return;

  var css = getComputedStyle(document.documentElement);
  function token(name, fallback) {
    var v = css.getPropertyValue(name);
    return (v && v.trim()) || fallback;
  }
  var series = token("--chart-series", "#338ced");
  var seriesHover = token("--chart-series-hover", "#5aa2f1");
  var grid = token("--chart-grid", "#262d3a");
  var axis = token("--border", "#2a3140");
  var ink = token("--muted", "#8b95a7");
  var reduceMotion = window.matchMedia && window.matchMedia("(prefers-reduced-motion: reduce)").matches;

  Chart.defaults.color = ink;
  Chart.defaults.font.family = 'system-ui, -apple-system, "Segoe UI", Roboto, sans-serif';

  function read(id) {
    var el = document.getElementById(id);
    if (!el) return null;
    try {
      return JSON.parse(el.textContent);
    } catch (e) {
      return null;
    }
  }

  function valid(d) {
    return d && Array.isArray(d.labels) && Array.isArray(d.values) &&
      d.labels.length === d.values.length && d.labels.length > 0 &&
      d.labels.every(function (l) { return typeof l === "string"; }) &&
      d.values.every(function (v) { return typeof v === "number" && isFinite(v) && v >= 0; });
  }

  // Only same-site explorer links are followed.
  function linkAt(d, i) {
    var l = Array.isArray(d.links) ? d.links[i] : null;
    return typeof l === "string" && l.indexOf("/logs?") === 0 ? l : null;
  }

  function draw(canvasId, dataId) {
    var canvas = document.getElementById(canvasId);
    var d = read(dataId);
    if (!canvas || !valid(d)) return;
    var horizontal = d.horizontal === true;
    var unit = typeof d.unit === "string" ? d.unit : "";
    var valueAxis = horizontal ? "x" : "y";
    var categoryAxis = horizontal ? "y" : "x";

    var scales = {};
    scales[valueAxis] = {
      beginAtZero: true,
      border: { display: false },
      grid: { color: grid, lineWidth: 1 },
      ticks: { precision: 0 }
    };
    scales[categoryAxis] = {
      border: { color: axis },
      grid: { display: false },
      ticks: { autoSkip: true, maxRotation: 0 }
    };

    new Chart(canvas, {
      type: "bar",
      data: {
        labels: d.labels,
        datasets: [{
          label: typeof d.label === "string" ? d.label : "",
          data: d.values,
          backgroundColor: series,
          hoverBackgroundColor: seriesHover,
          // 4px rounded data end, square at the baseline; thin bars.
          borderRadius: 4,
          borderSkipped: "start",
          maxBarThickness: 24,
          categoryPercentage: 0.9,
          barPercentage: 0.9
        }]
      },
      options: {
        indexAxis: horizontal ? "y" : "x",
        responsive: true,
        maintainAspectRatio: false,
        animation: reduceMotion ? false : { duration: 250 },
        interaction: { mode: "index", intersect: false, axis: categoryAxis },
        scales: scales,
        plugins: {
          legend: { display: false }, // single series: the heading names it
          tooltip: {
            displayColors: false,
            callbacks: {
              label: function (ctx) {
                return ctx.parsed[valueAxis].toLocaleString() + " " + unit;
              }
            }
          }
        },
        onHover: function (evt, elements) {
          var target = evt.native && evt.native.target;
          if (target) target.style.cursor = elements.length && linkAt(d, elements[0].index) ? "pointer" : "default";
        },
        onClick: function (evt, elements) {
          if (!elements.length) return;
          var link = linkAt(d, elements[0].index);
          if (link) window.location.assign(link);
        }
      }
    });
  }

  draw("error-chart", "error-chart-data");
  draw("service-chart", "service-chart-data");
})();
