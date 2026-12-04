import test from "node:test";
import assert from "node:assert/strict";
import { routePoints, mapLayout, position } from "../delivery_web/map.mjs";
test("map uses actual valid route coordinates and rejects invalid positions", () => {
  assert.deepEqual(
    routePoints({
      routes: [
        {
          geometry: {
            coordinates: [
              [3.37, 6.51],
              [null, 6],
              [3.35, 6.5],
              [999, 5],
            ],
          },
        },
      ],
    }),
    [
      [3.37, 6.51],
      [3.35, 6.5],
    ],
  );
  assert.equal(position({ latitude: NaN, longitude: 3 }), null);
  assert.equal(position({ latitude: 6, longitude: 999 }), null);
  const points = [
    [3.371, 6.519],
    [3.36, 6.512],
    [3.3498, 6.5013],
  ];
  const map = mapLayout(points, 400, 180);
  assert.ok(map.zoom >= 3 && map.zoom <= 16);
  for (const point of points) {
    const [x, y] = map.project(point);
    assert.ok(x >= 20 && x <= 380);
    assert.ok(y >= 20 && y <= 160);
  }
  assert.equal(mapLayout([], 400, 180), null);
});

test("recipient web colors follow the Rider brand tokens in both themes", async () => {
  const { readFile } = await import("node:fs/promises");
  const css = await readFile(
    new URL("../delivery_web/style.css", import.meta.url),
    "utf8",
  );
  const tokens = await readFile(
    new URL(
      "../../../../../apps/rider/lib/theme/heygo_tokens.dart",
      import.meta.url,
    ),
    "utf8",
  );
  for (const [name, variable] of [
    ["danfoYellowLight", "yellow"],
    ["nightLight", "night"],
    ["goGreenLight", "green"],
    ["goGreenDark", "code-green"],
    ["surfaceLight", "surface"],
    ["surfaceRaisedLight", "raised"],
  ]) {
    const match = tokens.match(
      new RegExp(`${name} = Color\\(0xff([0-9a-f]{6})\\)`),
    );
    assert.ok(match, name);
    const actual = css.match(new RegExp(`--${variable}:\\s*#([0-9a-f]+)`));
    assert.ok(actual, variable);
    const hex =
      actual[1].length === 3
        ? actual[1]
            .split("")
            .map((v) => v + v)
            .join("")
        : actual[1];
    assert.equal(hex, match[1], variable);
  }
  assert.match(css, /@media\s*\(prefers-color-scheme:\s*dark\)/);
  assert.match(css, /\.code-card\s*\{\s*background:\s*var\(--night\)/);
});
