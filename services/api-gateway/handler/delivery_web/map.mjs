// Only coordinates belonging to the verified delivery enter this map. Tiles
// cover the visible viewport only and keep normal browser cache behaviour.
export function routePoints(value) {
  const route = value?.routes?.[0] ?? value;
  const points = route?.geometry?.coordinates;
  if (!Array.isArray(points)) return [];
  return points.filter(
    (p) =>
      Array.isArray(p) &&
      p.length === 2 &&
      p.every(Number.isFinite) &&
      Math.abs(p[0]) <= 180 &&
      Math.abs(p[1]) <= 85.0511,
  );
}
export function position(point) {
  if (
    !point ||
    !Number.isFinite(point.longitude) ||
    !Number.isFinite(point.latitude)
  )
    return null;
  return Math.abs(point.longitude) <= 180 && Math.abs(point.latitude) <= 85.0511
    ? [point.longitude, point.latitude]
    : null;
}
function world([lon, lat], z) {
  const size = 256 * 2 ** z,
    sine = Math.sin((lat * Math.PI) / 180);
  return [
    ((lon + 180) / 360) * size,
    (0.5 - Math.log((1 + sine) / (1 - sine)) / (4 * Math.PI)) * size,
  ];
}
export function mapLayout(points, width, height) {
  if (!points.length || width <= 0 || height <= 0) return null;
  let zoom = 16,
    projected;
  for (; zoom >= 3; zoom--) {
    projected = points.map((p) => world(p, zoom));
    const xs = projected.map((p) => p[0]),
      ys = projected.map((p) => p[1]);
    if (
      Math.max(...xs) - Math.min(...xs) <= width - 48 &&
      Math.max(...ys) - Math.min(...ys) <= height - 48
    )
      break;
  }
  const xs = projected.map((p) => p[0]),
    ys = projected.map((p) => p[1]);
  const left = (Math.min(...xs) + Math.max(...xs) - width) / 2;
  const top = (Math.min(...ys) + Math.max(...ys) - height) / 2;
  return {
    zoom,
    left,
    top,
    project: (p) => {
      const [x, y] = world(p, zoom);
      return [x - left, y - top];
    },
  };
}
export function renderMap(element, job) {
  const route = routePoints(job.route),
    rider = position(job.riderLocation),
    destination = position(job.dropoff);
  const points = [...route, ...[rider, destination].filter(Boolean)];
  const width = element.clientWidth || 400,
    height = element.clientHeight || 168;
  const layout = mapLayout(points, width, height),
    svg = element.querySelector("svg"),
    tiles = element.querySelector(".tiles");
  element.hidden = !layout;
  if (!layout) {
    tiles.replaceChildren();
    svg.replaceChildren();
    return;
  }
  svg.setAttribute("viewBox", `0 0 ${width} ${height}`);
  svg.replaceChildren();
  const namespace = "http://www.w3.org/2000/svg";
  const shape = (tag, attributes) => {
    const node = document.createElementNS(namespace, tag);
    for (const [name, value] of Object.entries(attributes))
      node.setAttribute(name, value);
    svg.append(node);
    return node;
  };
  if (route.length > 1)
    shape("polyline", {
      points: route.map((p) => layout.project(p).join(",")).join(" "),
      fill: "none",
      stroke: "#007a43",
      "stroke-width": 4,
      "stroke-linecap": "round",
      "stroke-linejoin": "round",
    });
  const marker = (point, color, radius) => {
    if (!point) return;
    const [x, y] = layout.project(point);
    shape("circle", { cx: x, cy: y, r: radius + 2, fill: "#fff" });
    shape("circle", { cx: x, cy: y, r: radius, fill: color });
  };
  marker(route[0], "#007a43", 4);
  marker(destination ?? route.at(-1), "#007a43", 6);
  marker(rider, "#0b1d14", 8);
  marker(rider, "#ffc629", 3);
  const { zoom, left, top } = layout,
    grid = 2 ** zoom;
  const sources = new Set();
  const failure = element.querySelector(".map-unavailable");
  failure.hidden = true;
  for (
    let x = Math.floor(left / 256);
    x <= Math.floor((left + width) / 256);
    x++
  ) {
    for (
      let y = Math.floor(top / 256);
      y <= Math.floor((top + height) / 256);
      y++
    ) {
      if (y < 0 || y >= grid) continue;
      const src = `https://tile.openstreetmap.org/${zoom}/${((x % grid) + grid) % grid}/${y}.png`;
      sources.add(src);
      let img = Array.from(tiles.children).find((child) => child.src === src);
      if (!img) {
        img = document.createElement("img");
        img.alt = "";
        img.referrerPolicy = "origin";
        img.decoding = "async";
        img.onerror = () => {
          img.dataset.failed = "true";
          failure.hidden = false;
        };
        img.onload = () => {
          delete img.dataset.failed;
          failure.hidden = !Array.from(tiles.children).some(
            (tile) => tile.dataset.failed,
          );
        };
        img.src = src;
        tiles.append(img);
      }
      img.style.left = `${x * 256 - left}px`;
      img.style.top = `${y * 256 - top}px`;
    }
  }
  for (const img of Array.from(tiles.children))
    if (!sources.has(img.src)) img.remove();
  failure.hidden = !Array.from(tiles.children).some(
    (tile) => tile.dataset.failed,
  );
}
