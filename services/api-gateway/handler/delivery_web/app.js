import { renderMap } from "./map.mjs";
const $ = (id) => document.getElementById(id);
const code = document.body.dataset.code;
const scope = `/t/${encodeURIComponent(code)}`;
let access = "",
  challenge = "",
  pinChallenge = "",
  phone = "",
  deliveryId = "",
  job = null;
let busy = false,
  generation = 0,
  timer,
  hideReplacement = false,
  resetKey,
  requestKey,
  requestId;
const terminals = new Set(["delivered", "returned", "cancelled", "expired"]);
const statuses = {
  awaiting_payment: "Waiting for payment",
  scheduled: "Delivery scheduled",
  searching: "Finding a rider",
  assigned: "Rider assigned",
  collected: "Package collected",
  returning: "Package returning to sender",
  returned: "Package returned",
  delivered: "Package delivered",
  cancelled: "Delivery cancelled",
  expired: "No rider found",
};
const time = (value) => {
  const date = new Date(value ?? "");
  return Number.isFinite(date.getTime())
    ? new Intl.DateTimeFormat(undefined, {
        hour: "numeric",
        minute: "2-digit",
      }).format(date)
    : "";
};
const text = (id, value) => {
  $(id).textContent = value;
};
function notice(message, error = false) {
  text("message", message);
  $("message").hidden = !message;
  $("message").classList.toggle("error", error);
}
function secureClear() {
  clearInterval(timer);
  generation++;
  access = "";
  job = null;
  hideReplacement = false;
  pinChallenge = "";
  challenge = "";
  deliveryId = "";
  resetKey = undefined;
  requestKey = undefined;
  requestId = undefined;
  phone = "";
  $("phone").value = "";
  $("tracking").hidden = true;
  $("verification").hidden = false;
  $("phone-form").hidden = false;
  $("otp-form").hidden = true;
  $("pin-form").hidden = true;
  $("digits").replaceChildren();
  $("map").querySelector(".tiles").replaceChildren();
  $("map").querySelector("svg").replaceChildren();
  for (const id of [
    "greeting",
    "headline",
    "rider-name",
    "vehicle",
    "handover-help",
    "complete-title",
    "complete-details",
    "reference",
    "pickup-time",
    "avatar",
  ])
    text(id, "");
  $("sms-fallback").hidden = true;
  $("sms-fallback").removeAttribute("href");
  $("otp").value = "";
  $("pin").value = "";
  $("help-details").value = "";
  $("help-form").hidden = true;
}
async function request(path, body, authenticated = true) {
  const headers = { Accept: "application/json" };
  if (body !== undefined) headers["Content-Type"] = "application/json";
  if (authenticated && access) headers.Authorization = `Bearer ${access}`;
  const result = await fetch(path, {
    method: body === undefined ? "GET" : "POST",
    headers,
    body: body === undefined ? undefined : JSON.stringify(body),
    credentials: "omit",
    cache: "no-store",
    referrerPolicy: "no-referrer",
    signal: AbortSignal.timeout(15000),
  });
  const data = await result.json().catch(() => ({}));
  if (!result.ok) {
    if (result.status === 429) clearInterval(timer);
    if (result.status === 401 && authenticated) secureClear();
    const err = new Error(
      result.status === 429
        ? "Too many requests. Please wait a minute before trying again."
        : (data.error?.message ??
          "Tracking is temporarily unavailable. Please try again."),
    );
    err.status = result.status;
    throw err;
  }
  if (!data.data)
    throw new Error("Tracking is temporarily unavailable. Please try again.");
  return data.data;
}
async function run(work) {
  if (busy) return;
  const current = generation;
  busy = true;
  notice("");
  for (const node of document.querySelectorAll("button")) node.disabled = true;
  try {
    await work(current);
  } catch (error) {
    if (current === generation || error.status === 401)
      notice(
        ["TimeoutError", "AbortError"].includes(error.name)
          ? "The request timed out. Please try again."
          : error.message,
        true,
      );
  } finally {
    busy = false;
    for (const node of document.querySelectorAll("button"))
      node.disabled = document.body.dataset.available !== "true";
  }
}
function privatePath(suffix = "") {
  return `/recipient/deliveries/${encodeURIComponent(deliveryId)}${suffix}`;
}
function apply(value) {
  if (job && job.id === value.id && value.revision < job.revision) return;
  job = value;
  render();
}
async function refresh(current = generation) {
  if (!access) {
    const status = await publicStatus();
    if (current !== generation) return;
    deliveryId = status.id;
    text("public-status", statuses[status.stage] ?? "Delivery booked");
    return;
  }
  const value = await request(privatePath());
  if (current !== generation) return;
  apply(value);
}
// Public tracking uses the capability as a bearer, not the account session.
async function publicStatus() {
  const result = await fetch("/delivery-tracking", {
    headers: { Authorization: `Bearer ${code}`, Accept: "application/json" },
    cache: "no-store",
    credentials: "omit",
    referrerPolicy: "no-referrer",
    signal: AbortSignal.timeout(15000),
  });
  const data = await result.json().catch(() => ({}));
  if (!result.ok || !data.data) {
    if (result.status === 429) clearInterval(timer);
    throw new Error(
      result.status === 429
        ? "Too many requests. Please wait a minute before trying again."
        : (data.error?.message ??
          "Tracking is temporarily unavailable. Please try again."),
    );
  }
  return data.data;
}
// Account access stays in this tab's memory; no auth/custody code is saved in
// localStorage, cookies, URLs, analytics or public HTML.
async function acceptSession(data, current) {
  if (current !== generation) return;
  if (data.requiresPin) {
    pinChallenge = data.challengeToken;
    $("otp-form").hidden = true;
    $("pin-form").hidden = false;
    $("pin").focus();
    return;
  }
  access = data.accessToken;
  $("otp").value = "";
  $("pin").value = "";
  challenge = "";
  pinChallenge = "";
  if (!access) throw new Error("Phone verification could not be completed.");
  const status = await publicStatus();
  if (current !== generation) return;
  deliveryId = status.id;
  try {
    const value = await request(privatePath());
    if (current !== generation) return;
    apply(value);
  } catch (error) {
    const token = access;
    secureClear();
    fetch("/auth/logout", {
      method: "POST",
      headers: { Authorization: `Bearer ${token}` },
      credentials: "omit",
    }).catch(() => {});
    const failure = new Error(
      error.status === 404
        ? "This phone is not the recipient for this delivery. Use the number given to the sender."
        : error.message,
    );
    failure.status = 401;
    throw failure;
  }
  startPolling();
}
function render() {
  if (!job) return;
  $("verification").hidden = true;
  $("tracking").hidden = false;
  const done = job.stage === "delivered",
    ended = terminals.has(job.stage),
    rider = job.partnerName || "your rider",
    sender = job.senderName || "your sender",
    recipient = job.recipientName || "there";
  $("live-view").hidden = done;
  $("completed-view").hidden = !done;
  text("reference", `Booking ${job.bookingReference || "reference pending"}`);
  text(
    "pickup-time",
    job.pickedUpAt && !done ? `Picked up at ${time(job.pickedUpAt)}` : "",
  );
  if (done) {
    $("digits").replaceChildren();
    $("sms-fallback").hidden = true;
    $("sms-fallback").removeAttribute("href");
    $("map").querySelector(".tiles").replaceChildren();
    $("map").querySelector("svg").replaceChildren();
    clearInterval(timer);
    text("complete-title", `You’ve got it, ${recipient}`);
    text(
      "complete-details",
      `From ${sender} · delivered by ${rider}${time(job.deliveredAt) ? ` at ${time(job.deliveredAt)}` : ""}`,
    );
    $("stars").replaceChildren();
    for (let star = 1; star <= 5; star++) {
      const button = document.createElement("button");
      button.type = "button";
      button.setAttribute("aria-label", `Rate ${star} stars`);
      button.setAttribute("aria-pressed", String(star === job.submittedRating));
      button.classList.toggle("selected", star <= (job.submittedRating || 0));
      const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
      svg.setAttribute("viewBox", "0 0 24 24");
      svg.setAttribute("aria-hidden", "true");
      const path = document.createElementNS(svg.namespaceURI, "path");
      path.setAttribute(
        "d",
        "m12 2.5 2.95 5.98 6.6.96-4.77 4.65 1.13 6.57L12 17.56l-5.91 3.1 1.13-6.57L2.45 9.44l6.6-.96Z",
      );
      svg.append(path);
      button.append(svg);
      button.onclick = () =>
        run(async (current) => {
          await request(privatePath("/rating"), { rating: star });
          if (current !== generation) return;
          job = { ...job, submittedRating: star };
          render();
          notice("Rating saved. Thank you.");
        });
      $("stars").append(button);
    }
  } else {
    text("greeting", `Hey ${recipient},`);
    text(
      "headline",
      job.stage === "collected"
        ? `Your package from ${sender} ${time(job.arrivalAt) ? `arrives around ${time(job.arrivalAt)}` : "is on the way"}`
        : statuses[job.stage] || "Delivery booked",
    );
    renderMap($("map"), job);
    const handover = job.stage === "collected";
    $("code-actions").hidden = !handover;
    $("code-card").hidden = !handover || hideReplacement || !job.deliveryCode;
    $("reset-help").hidden = !handover || !hideReplacement;
    $("digits").replaceChildren();
    if (handover && !hideReplacement && job.deliveryCode) {
      for (const digit of job.deliveryCode) {
        const span = document.createElement("span");
        span.className = "digit";
        span.textContent = digit;
        $("digits").append(span);
      }
    }
    text(
      "handover-help",
      `Give it to ${rider} only once the package is in your hands.`,
    );
    $("rider-card").hidden = ended || !job.partnerName;
    text("avatar", rider.slice(0, 1).toUpperCase());
    text("rider-name", rider);
    const vehicle = job.vehicle || {};
    text(
      "vehicle",
      [vehicle.color, vehicle.model, vehicle.plate || job.plate]
        .filter(Boolean)
        .join(" · ") || "Vehicle details unavailable",
    );
    $("call").hidden = !handover;
    $("not-home").hidden = ended;
    $("received").hidden = ended;
    if (ended) clearInterval(timer);
  }
  if (ended) {
    $("help-kind").value = "problem";
    $("help-kind").disabled = true;
  } else {
    $("help-kind").disabled = false;
  }
}
function startPolling() {
  clearInterval(timer);
  if (job && terminals.has(job.stage)) return;
  timer = setInterval(() => {
    if (document.visibilityState === "visible" && !busy)
      run((current) => refresh(current));
  }, 15000);
}
// Verify only the phone on this delivery. The server then reuses normal OTP
// budgets and provider configuration; delivery-code SMS never uses a provider.
async function sendOTP(current) {
  phone = $("phone").value.trim();
  const data = await request(`${scope}/otp`, { phone }, false);
  if (current !== generation) return;
  challenge = data.challengeId;
  $("phone-form").hidden = true;
  $("otp-form").hidden = false;
  notice("Verification SMS request accepted. Enter the code when it arrives.");
  $("otp").focus();
}
$("phone-form").onsubmit = (event) => {
  event.preventDefault();
  run(sendOTP);
};
$("resend").onclick = () => run(sendOTP);
$("change-phone").onclick = () => {
  $("phone-form").hidden = false;
  $("otp-form").hidden = true;
  $("otp").value = "";
  notice("");
};
$("otp-form").onsubmit = (event) => {
  event.preventDefault();
  run(async (current) =>
    acceptSession(
      await request(
        "/auth/phone/otp/verify",
        {
          phone,
          challengeId: challenge,
          code: $("otp").value,
          deviceName: "Recipient web tracking",
        },
        false,
      ),
      current,
    ),
  );
};
$("pin-form").onsubmit = (event) => {
  event.preventDefault();
  run(async (current) =>
    acceptSession(
      await request(
        "/auth/2fa/verify",
        { challengeToken: pinChallenge, pin: $("pin").value },
        false,
      ),
      current,
    ),
  );
};
$("reset").onclick = () =>
  run(async (current) => {
    const revision = job.revision;
    if (!resetKey || resetKey.revision !== revision)
      resetKey = { revision, id: crypto.randomUUID() };
    await request(`/deliveries/${encodeURIComponent(deliveryId)}/codes/reset`, {
      phase: "delivery",
      expectedRevision: revision,
      requestId: resetKey.id,
    });
    if (current !== generation) return;
    hideReplacement = true;
    $("sms-fallback").hidden = true;
    $("sms-fallback").removeAttribute("href");
    render();
    notice("Code reset. Request a new SMS.");
    const value = await request(privatePath());
    if (current !== generation) return;
    apply(value);
    resetKey = null;
  });
$("sms").onclick = () =>
  run(async (current) => {
    const value = await request(privatePath());
    if (current !== generation) return;
    if (
      value.stage !== "collected" ||
      !/^\d{6}$/.test(value.deliveryCode || "")
    ) {
      apply(value);
      throw new Error("The delivery code is not available at this stage.");
    }
    hideReplacement = false;
    apply(value);
    const body = `Your heyGo delivery code is ${value.deliveryCode}. Share it only once the package is in your hands.`;
    const uri = `sms:${/iPad|iPhone|iPod/.test(navigator.userAgent) ? "&" : "?"}body=${encodeURIComponent(body)}`;
    $("sms-fallback").href = uri;
    $("sms-fallback").hidden = false;
    notice("Your Messages draft is ready. You choose whether to send it.");
    window.location.href = uri;
  });
$("call").onclick = () =>
  run(async (current) => {
    const value = await request(privatePath("/contact"));
    if (current !== generation) return;
    if (!/^\+?[0-9]{7,15}$/.test(value.phone || ""))
      throw new Error("Calling your rider is unavailable.");
    window.location.href = `tel:${value.phone}`;
  });
function toggleHelp() {
  const open = $("help-form").hidden;
  $("help-form").hidden = !open;
  $("not-home").setAttribute("aria-expanded", String(open));
  $("report").setAttribute("aria-expanded", String(open));
  if (open) $("help-form").scrollIntoView({ block: "start" });
}
$("not-home").onclick = toggleHelp;
$("report").onclick = toggleHelp;
$("help-form").onsubmit = (event) => {
  event.preventDefault();
  run(async (current) => {
    const kind = terminals.has(job.stage) ? "problem" : $("help-kind").value,
      details = $("help-details").value.trim();
    if (details.length < 3)
      throw new Error("Tell Support a little more about what you need.");
    const key = JSON.stringify([deliveryId, kind, details]);
    if (requestKey !== key) {
      requestKey = key;
      requestId = crypto.randomUUID();
    }
    await request(privatePath("/requests"), { kind, details, requestId });
    if (current !== generation) return;
    $("help-form").hidden = true;
    $("help-details").value = "";
    notice(
      "Request recorded for Support review. Your delivery details have not changed.",
    );
  });
};
$("received").onclick = () =>
  run(async (current) => {
    await refresh(current);
    if (current === generation && job.stage !== "delivered")
      notice("Rating is available once your rider confirms delivery.");
  });
$("refresh").onclick = () => run((current) => refresh(current));
$("sign-out").onclick = () =>
  run(async () => {
    const token = access;
    secureClear();
    await fetch("/auth/logout", {
      method: "POST",
      headers: { Authorization: `Bearer ${token}` },
      credentials: "omit",
      cache: "no-store",
    });
    notice("Signed out. Verify your phone to view this delivery again.");
  });
window.addEventListener("pagehide", () => {
  clearInterval(timer);
  secureClear();
});
window.addEventListener("pageshow", (event) => {
  if (event.persisted) {
    secureClear();
    notice("Verify your phone to reopen this delivery.");
  }
});
document.addEventListener("visibilitychange", () => {
  if (document.visibilityState === "visible" && access && !busy)
    run((current) => refresh(current));
});
if (document.body.dataset.available === "true")
  run(async (current) => {
    const status = await publicStatus();
    if (current !== generation) return;
    deliveryId = status.id;
    text("public-status", statuses[status.stage] || "Delivery booked");
  });

window.addEventListener("resize", () => {
  if (job && !terminals.has(job.stage)) renderMap($("map"), job);
});
