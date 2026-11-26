// Live asset list: polls /api/assets every 2s, filters by the search box, and
// highlights the floor-plan sector each matching asset is in. Gateway markers
// are dimmed when their heartbeat goes quiet, so a dead gateway is visible on
// the map rather than only in the API.
(function () {
  "use strict";

  const search = document.getElementById("search");
  const cards = document.getElementById("cards");
  const empty = document.getElementById("empty");
  const sectors = Array.from(document.querySelectorAll("#floorplan .sector"));
  const gwDots = Array.from(document.querySelectorAll("#floorplan .gw"));
  const assetDots = document.getElementById("assetdots");
  const triDots = document.getElementById("tridots");
  const robDots = document.getElementById("robdots");

  const POLL_MS = 2000;
  const GW_DEAD_S = 30; // no heartbeat for this long = gateway is down

  function agoText(a) {
    if (a.seconds_since < 0) return "never seen";
    const s = a.seconds_since;
    const when =
      s < 60 ? s + "s ago" :
      s < 3600 ? Math.floor(s / 60) + "m ago" :
      new Date(a.last_seen).toLocaleString();
    return (a.online ? "last seen " : "offline — last seen ") +
      (a.online || !a.zone ? "" : a.zone + " ") + when;
  }

  // Position dots persist across polls (keyed by minor) rather than being
  // rebuilt each render, so the CSS left/top transition can animate a beacon
  // gliding between estimates instead of jump-cutting every 2s.
  const dotEls = new Map();
  // Trilaterate() dots (tracker.go), shown alongside the weighted-centroid
  // ones above for comparison. Separate layer/map: it has its own
  // online/has_* gate and needs 3+ fresh gateways, so it's on far less often.
  const triDotEls = new Map();
  // Same trilateration through the robust filter (robust.go): outlier gate,
  // median, One Euro. Also compared side by side.
  const robDotEls = new Map();

  function renderDotLayer(assets, els, layer, className, onlineKey, xKey, yKey, labelSuffix) {
    const seen = new Set();
    for (const a of assets) {
      if (!a.online || !a[onlineKey]) continue;
      seen.add(a.minor);
      let el = els.get(a.minor);
      if (!el) {
        el = document.createElement("div");
        el.className = className;
        els.set(a.minor, el);
        layer.append(el);
      }
      el.style.left = (a[xKey] * 100).toFixed(2) + "%";
      el.style.top = (a[yKey] * 100).toFixed(2) + "%";
      el.title = a.name + labelSuffix;
    }
    for (const [minor, el] of els) {
      if (!seen.has(minor)) {
        el.remove();
        els.delete(minor);
      }
    }
  }

  function renderPositions(assets) {
    renderDotLayer(assets, dotEls, assetDots, "assetdot", "has_position", "x", "y", " (estimated)");
    renderDotLayer(assets, triDotEls, triDots, "tridot", "has_trilateration", "tri_x", "tri_y", " (trilaterated, EMA)");
    renderDotLayer(assets, robDotEls, robDots, "robdot", "has_robust", "rob_x", "rob_y", " (trilaterated, robust filter)");
  }

  function render(assets) {
    cards.textContent = "";
    empty.hidden = assets.length > 0;
    renderPositions(assets);

    const hitZones = new Set();
    for (const a of assets) {
      if (a.online && a.zone) hitZones.add(a.zone);

      const card = document.createElement("div");
      card.className = "card";

      const top = document.createElement("div");
      top.className = "top";
      const dot = document.createElement("span");
      dot.className = "dot " + (a.online ? "on" : "off");
      const name = document.createElement("span");
      name.className = "name";
      name.textContent = a.name;
      const zone = document.createElement("span");
      zone.className = "zonelabel";
      zone.textContent = a.online ? a.zone : "";
      top.append(dot, name, zone);

      const meta = document.createElement("div");
      meta.className = "meta";
      const bits = [agoText(a)];
      if (a.online && a.proximity) bits.push(a.proximity + " (" + a.rssi + " dBm)");
      meta.textContent = bits.join(" · ");

      card.append(top, meta);
      cards.append(card);
    }

    // Light up every sector holding a listed asset. With the search box empty
    // that is the whole fleet at a glance; typing narrows it to one asset.
    for (const box of sectors) {
      box.classList.toggle("hit", hitZones.has(box.dataset.zone));
    }
  }

  function renderGateways(gws) {
    const dead = new Set();
    for (const g of gws) {
      if (g.seconds_since < 0 || g.seconds_since > GW_DEAD_S) dead.add(g.mac);
    }
    for (const d of gwDots) d.classList.toggle("dead", dead.has(d.dataset.gw));
  }

  let inflight = null;
  async function refresh() {
    if (inflight) inflight.abort();
    inflight = new AbortController();
    const signal = inflight.signal;
    try {
      const q = encodeURIComponent(search.value.trim());
      const [assetsRes, gwRes] = await Promise.all([
        fetch("/api/assets?q=" + q, { signal }),
        fetch("/api/gateways", { signal }),
      ]);
      if (assetsRes.ok) render(await assetsRes.json());
      if (gwRes.ok) renderGateways(await gwRes.json());
    } catch (e) {
      if (e.name !== "AbortError") console.error(e);
    }
  }

  search.addEventListener("input", refresh);
  refresh();
  setInterval(refresh, POLL_MS);
})();
