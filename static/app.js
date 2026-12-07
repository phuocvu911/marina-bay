// Live asset list: polls /api/assets every 2s, filters by the search box, and
// draws each matching asset's estimated positions on the map. Gateway markers
// are dimmed when their heartbeat goes quiet, so a dead gateway is visible on
// the map rather than only in the API.
(function () {
  "use strict";

  const search = document.getElementById("search");
  const cards = document.getElementById("cards");
  const empty = document.getElementById("empty");
  const gwDots = Array.from(document.querySelectorAll("#floorplan .gw"));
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

  // Position markers persist across polls (keyed by minor) rather than being
  // rebuilt each render, so the CSS left/top transition can animate a beacon
  // gliding between estimates instead of jump-cutting every 2s. Positions are
  // trilateration through the robust filter (robust.go).
  const robDotEls = new Map();

  function sinceText(iso) {
    const s = Math.max(0, Math.round((Date.now() - new Date(iso)) / 1000));
    return s < 60 ? s + " s ago" :
      s < 3600 ? Math.floor(s / 60) + " min ago" :
      new Date(iso).toLocaleString();
  }

  function qualityText(a) {
    const bits = [a.rob_gateways + " synchronized gateways"];
    if (Number.isFinite(a.rob_residual_m)) bits.push("residual " + a.rob_residual_m.toFixed(1) + " m");
    if (Number.isFinite(a.rob_hdop)) bits.push("HDOP " + a.rob_hdop.toFixed(1));
    if (a.rob_snap_m > 0.5) bits.push("land snap " + a.rob_snap_m.toFixed(1) + " m");
    return bits.join(", ");
  }

  function renderDotLayer(assets, els, layer, className, onlineKey, xKey, yKey, labelSuffix) {
    const seen = new Set();
    for (const a of assets) {
      // Live while 3+ gateways hear the asset. Otherwise (fewer gateways, or
      // offline) the server still sends the previous known position, drawn
      // faded.
      if (!a[onlineKey]) continue;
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
      el.classList.toggle("held", !a.rob_live);
      el.title = a.name + labelSuffix + (a.rob_live
        ? " (" + qualityText(a) + ")"
        : " (previous known location, " + sinceText(a.rob_at) + ")");
    }
    for (const [minor, el] of els) {
      if (!seen.has(minor)) {
        el.remove();
        els.delete(minor);
      }
    }
  }

  function renderPositions(assets) {
    renderDotLayer(assets, robDotEls, robDots, "robdot", "has_robust", "rob_x", "rob_y", "");
  }

  function render(assets) {
    cards.textContent = "";
    empty.hidden = assets.length > 0;
    renderPositions(assets);

    for (const a of assets) {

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
      if (a.has_robust) {
        bits.push(a.rob_live ? "position: " + qualityText(a) : "position: previous known");
      }
      meta.textContent = bits.join(" · ");

      card.append(top, meta);
      cards.append(card);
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
