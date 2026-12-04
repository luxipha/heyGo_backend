import test from "node:test";
import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import vm from "node:vm";
import { JSDOM, VirtualConsole } from "jsdom";
const root = new URL("../delivery_web/", import.meta.url);
// With the website checkout present, every UI request also traverses the real
// same-origin bridge. Backend-only CI can still run the isolated client tests.
let website;
try {
  website = await import(
    "../../../../../apps/landing/worker/delivery-tracking.js"
  );
} catch (error) {
  if (error.code !== "ERR_MODULE_NOT_FOUND") throw error;
}

const id = "00000000-0000-4000-8000-000000000123",
  code = "ABCDEFGHKMNP2345";
async function setup(t, changes = {}) {
  const state = {
    stage: "collected",
    revision: 5,
    deliveryCode: "391528",
    rating: 0,
    providerDown: false,
    requiresPin: false,
    phone: "+2348012345678",
    calls: [],
    requests: [],
    ...changes,
  };
  let html = await readFile(new URL("page.html", root), "utf8");
  html = html
    .replaceAll("{{.Code}}", code)
    .replaceAll("{{.Available}}", "true")
    .replaceAll("{{.Message}}", "Package collected")
    .replace(/\{\{if\s+not\s+\.Available\}\}disabled\{\{end\}\}/g, "");
  const errors = [];
  const console = new VirtualConsole();
  console.on("jsdomError", (e) => {
    if (e.type !== "not implemented") errors.push(e);
  });
  const dom = new JSDOM(html, {
    url: `https://heygo.test/t/${code}`,
    runScripts: "outside-only",
    pretendToBeVisual: true,
    virtualConsole: console,
  });
  const w = dom.window,
    $ = (key) => w.document.getElementById(key);
  w.AbortSignal = AbortSignal;
  w.HTMLElement.prototype.scrollIntoView = function () {};
  const snapshot = () => ({
    id,
    bookingReference: "Liyadu36",
    stage: state.stage,
    revision: state.revision,
    senderName: "Tolu",
    recipientName: "Ada",
    partnerName: "Emeka",
    vehicle: { color: "Silver", model: "Corolla", plate: "LSR 482 KJ" },
    arrivalAt: "2026-12-03T11:40:00Z",
    pickedUpAt: "2026-12-03T11:19:00Z",
    deliveredAt: "2026-12-03T11:36:00Z",
    dropoff: { latitude: 6.5013, longitude: 3.3498 },
    route: {
      routes: [
        {
          geometry: {
            coordinates: [
              [3.371, 6.519],
              [3.36, 6.512],
              [3.3498, 6.5013],
            ],
          },
        },
      ],
    },
    ...(state.stage === "collected"
      ? { deliveryCode: state.deliveryCode }
      : {}),
    submittedRating: state.rating || null,
  });
  const backend = async (path, options = {}) => {
    const body = options.body ? JSON.parse(options.body) : undefined;
    const auth = options.headers?.Authorization;
    state.calls.push({ path, method: options.method ?? "GET", body, auth });
    const result = (status, data) =>
      new Response(
        JSON.stringify(status < 400 ? { data } : { error: { message: data } }),
        { status },
      );
    if (path === "/delivery-tracking")
      return result(auth === `Bearer ${code}` ? 200 : 404, {
        id,
        stage: state.stage,
      });
    if (path.endsWith("/otp")) {
      if (![state.phone, "08012345678"].includes(body.phone))
        return result(
          403,
          "Use the recipient phone number given to the sender.",
        );
      if (state.providerDown)
        return result(503, "SMS sign-in is currently unavailable.");
      return result(202, { challengeId: "fake-challenge" });
    }
    if (path === "/auth/phone/otp/verify") {
      if (body.code !== "123456")
        return result(401, "The sign-in code is invalid or expired");
      return result(
        200,
        state.requiresPin
          ? { requiresPin: true, challengeToken: "pin-challenge" }
          : { accessToken: "test-account-session" },
      );
    }
    if (path === "/auth/2fa/verify")
      return body.pin === "2468"
        ? result(200, { accessToken: "test-account-session" })
        : result(401, "Incorrect PIN");
    if (auth !== "Bearer test-account-session")
      return result(401, "Verify your recipient phone first.");
    if (path === `/recipient/deliveries/${id}`) return result(200, snapshot());
    if (path.endsWith("/codes/reset")) {
      if (body.expectedRevision !== state.revision)
        return result(409, "This delivery has changed.");
      state.revision++;
      state.deliveryCode = "654321";
      return result(200, { reset: true, smsSent: false });
    }
    if (path.endsWith("/rating")) {
      if (state.stage !== "delivered")
        return result(404, "Delivery was not found.");
      state.rating = body.rating;
      return result(200, { saved: true });
    }
    if (path.endsWith("/requests")) {
      state.requests.push(body);
      return result(200, { saved: true });
    }
    if (path.endsWith("/contact"))
      return result(200, { phone: "+2348098765432" });
    if (path === "/auth/logout") return result(200, { signedOut: true });
    return result(404, "Unexpected route");
  };
  w.fetch = async (path, options = {}) => {
    if (!website) return backend(path, options);
    assert.equal(
      website.isDeliveryTrackingPath(path),
      true,
      `Missing website route: ${path}`,
    );
    return website.deliveryTracking(
      new Request(`https://heygo.test${path}`, options),
      { DELIVERY_API_ORIGIN: "https://gateway.example.test" },
      async (upstream) =>
        backend(new URL(upstream.url).pathname, {
          method: upstream.method,
          headers: { Authorization: upstream.headers.get("Authorization") },
          body: ["GET", "HEAD"].includes(upstream.method)
            ? undefined
            : await upstream.text(),
        }),
    );
  };
  const context = dom.getInternalVMContext();
  const module = new vm.SourceTextModule(
    await readFile(new URL("app.js", root), "utf8"),
    { context },
  );
  await module.link(
    async (specifier) =>
      new vm.SourceTextModule(
        await readFile(new URL(specifier, root), "utf8"),
        { context },
      ),
  );
  await module.evaluate();
  async function settle() {
    for (let i = 0; i < 100; i++) {
      await new Promise((r) => setTimeout(r, 1));
      if (!$("refresh").disabled) break;
    }
    assert.deepEqual(errors, []);
  }
  async function submit(form) {
    $(form).dispatchEvent(
      new w.Event("submit", { bubbles: true, cancelable: true }),
    );
    await settle();
  }
  async function click(target) {
    const el = typeof target === "string" ? $(target) : target;
    el.click();
    await settle();
  }
  async function login() {
    $("phone").value = state.phone;
    await submit("phone-form");
    $("otp").value = "123456";
    await submit("otp-form");
    if (state.requiresPin) {
      $("pin").value = "2468";
      await submit("pin-form");
    }
  }
  t.after(() => dom.window.close());
  await settle();
  return { state, w, $, settle, submit, click, login };
}
test("public link never exposes private recipient details or handover code", async (t) => {
  const { w, $, state } = await setup(t);
  assert.equal($("tracking").hidden, true);
  assert.equal($("verification").hidden, false);
  for (const privateValue of ["391528", "Tolu", "Emeka", id])
    assert.equal(w.document.body.textContent.includes(privateValue), false);
  assert.equal(
    state.calls.some((call) => call.path.startsWith("/recipient/")),
    false,
  );
});
test("wrong recipient, provider outage and incorrect OTP each show a visible failure", async (t) => {
  const { state, $, submit } = await setup(t);
  $("phone").value = "+2348000000000";
  await submit("phone-form");
  assert.match($("message").textContent, /recipient phone/);
  assert.equal($("message").hidden, false);
  $("phone").value = state.phone;
  state.providerDown = true;
  await submit("phone-form");
  assert.match($("message").textContent, /unavailable/);
  state.providerDown = false;
  await submit("phone-form");
  assert.match($("message").textContent, /request accepted/);
  $("otp").value = "000000";
  await submit("otp-form");
  assert.match($("message").textContent, /invalid or expired/);
  assert.equal($("tracking").hidden, true);
});
test("browser phone verification opens RW2 without an app or persisted auth token", async (t) => {
  const { w, $, login } = await setup(t);
  await login();
  assert.equal($("tracking").hidden, false);
  assert.equal($("verification").hidden, true);
  assert.match(
    $("headline").textContent,
    /Your package from Tolu arrives around/,
  );
  assert.equal($("digits").textContent, "391528");
  assert.equal($("vehicle").textContent, "Silver · Corolla · LSR 482 KJ");
  assert.equal($("help-form").hidden, true);
  assert.equal($("map").hidden, false);
  assert.equal(w.localStorage.length, 0);
  assert.equal(w.sessionStorage.length, 0);
  assert.equal(w.document.cookie, "");
  assert.equal(w.location.pathname, `/t/${code}`);
  assert.equal(w.location.search, "");
});
test("account PIN protection is preserved in the recipient web journey", async (t) => {
  const { $, submit } = await setup(t, { requiresPin: true });
  $("phone").value = "+2348012345678";
  await submit("phone-form");
  $("otp").value = "123456";
  await submit("otp-form");
  assert.equal($("pin-form").hidden, false);
  assert.equal($("tracking").hidden, true);
  $("pin").value = "0000";
  await submit("pin-form");
  assert.match($("message").textContent, /Incorrect PIN/);
  $("pin").value = "2468";
  await submit("pin-form");
  assert.equal($("tracking").hidden, false);
  assert.equal($("pin").value, "");
});
test("reset is separate and next explicit SMS drafts the replacement without a provider call", async (t) => {
  const { state, $, login, click } = await setup(t);
  await login();
  await click("reset");
  assert.equal($("message").textContent, "Code reset. Request a new SMS.");
  assert.equal($("code-card").hidden, true);
  assert.equal($("digits").textContent, "");
  assert.equal($("sms-fallback").hasAttribute("href"), false);
  const reset = state.calls.find((call) => call.path.endsWith("/codes/reset"));
  assert.equal(reset.body.expectedRevision, 5);
  assert.match(reset.body.requestId, /^[0-9a-f-]{36}$/);
  await click("sms");
  assert.equal($("digits").textContent, "654321");
  assert.equal($("sms-fallback").hidden, false);
  assert.match(decodeURIComponent($("sms-fallback").href), /654321/);
  assert.equal(
    state.calls.some((call) => call.path.endsWith("/codes")),
    false,
  );
  assert.equal(
    state.calls.filter((call) => call.path.endsWith("/otp")).length,
    1,
  );
  await click("reset");
  assert.equal(
    state.calls.filter((call) => call.path.endsWith("/codes/reset")).at(-1).body
      .expectedRevision,
    6,
  );
});
test("Won’t be home expands a real Support request and retains the tracking layout", async (t) => {
  const { state, $, login, click, submit } = await setup(t);
  await login();
  await click("not-home");
  assert.equal($("help-form").hidden, false);
  assert.equal($("not-home").getAttribute("aria-expanded"), "true");
  $("help-kind").value = "alternative_receiver";
  $("help-details").value = "My sister Ada will be at the gate.";
  await submit("help-form");
  assert.equal(state.requests[0].kind, "alternative_receiver");
  assert.equal($("help-form").hidden, true);
  assert.match($("message").textContent, /Support review/);
});
test("same browser page becomes RW3, persists rating and reports a delivered issue", async (t) => {
  const { state, $, login, click, submit } = await setup(t);
  await login();
  state.stage = "delivered";
  state.revision++;
  await click("refresh");
  assert.equal($("completed-view").hidden, false);
  assert.equal($("live-view").hidden, true);
  assert.equal($("digits").textContent, "");
  assert.equal($("complete-title").textContent, "You’ve got it, Ada");
  await click($("stars").children[3]);
  assert.equal(state.rating, 4);
  assert.equal($("stars").querySelectorAll(".selected").length, 4);
  await click("report");
  $("help-details").value = "The package arrived damaged.";
  await submit("help-form");
  assert.equal(state.requests.at(-1).kind, "problem");
});
test("sign out clears private DOM and disables the old SMS draft", async (t) => {
  const { w, $, login, click } = await setup(t);
  await login();
  await click("sms");
  await click("sign-out");
  assert.equal($("tracking").hidden, true);
  assert.equal($("digits").textContent, "");
  assert.equal($("sms-fallback").hasAttribute("href"), false);
  assert.equal(w.document.body.textContent.includes("Emeka"), false);
  assert.equal(w.document.body.textContent.includes("Tolu"), false);
  assert.equal($("phone").value, "");
});

test("map outage stays visible across refreshes without hiding the handover code", async (t) => {
  const { w, $, login, click } = await setup(t);
  await login();
  const tile = $("map").querySelector("img");
  tile.dispatchEvent(new w.Event("error"));
  assert.equal($("map").querySelector(".map-unavailable").hidden, false);
  await click("refresh");
  assert.equal($("map").querySelector(".map-unavailable").hidden, false);
  assert.equal($("digits").textContent, "391528");
});

test("verification forms never fall back to putting phone or OTP in a GET URL", async t => {
 const {w}=await setup(t);
 for(const form of w.document.querySelectorAll("form")) assert.equal(form.method,"post");
});
