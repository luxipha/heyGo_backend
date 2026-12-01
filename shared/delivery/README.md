# Local delivery API contract

Single pickup and drop-off, Express and same-direction scheduled deliveries.
No multi-stop/interstate bookings. The existing trip matcher, driver reservation,
market/radius, live socket/GPS, operating balance and approval gates are reused.
Partners may hold multiple accepted delivery jobs and one passenger ride. One pending offer is presented at a time. Mixed passenger/package jobs require the saved car/both-services sharing preference. Each job retains independent evidence and state; routes are not automatically combined. Gateway GPS updates fan out as separate trip/assignment-scoped events to every accepted active job; cancelled assignments receive no further location events.

## Configuration and activation

Migrations 142–156 are required. Migrations do not enable delivery pricing,
approve partners or configure production services. A market must have an approved,
effective geofence; delivery document policies/reviews and commercial rates must
be explicitly configured by authorized staff. Rate versions are immutable;
replaced/disabled rates invalidate unbooked quotes. Bookings retain their rate.

Runtime reuses the configured route provider, private object storage, Monnify
internal service authentication and the 32-byte Admin settings encryption key.
Prepayment uses Monnify checkout, never Rider GoCoin/ride credit. Verified email
is required by checkout. Sender/recipient phones use Nigerian E.164 format.
Delivery SMS uses existing SMS credentials and a separately configured,
provider-approved handover template (`GET/PUT /admin/settings/logistics-sms`).
No sign-in template is silently reused. SMS responses mean provider acceptance,
not handset delivery. A recipient can sign in through the existing verified-phone
web flow without installing the app.

## Routes

All ordinary responses use the existing `{data: ...}` envelope. Authenticated
routes use existing session authentication. Rider/Driver groups require their
respective roles. All private delivery responses are `Cache-Control: no-store`.

| Method and route | Purpose |
| --- | --- |
| POST `/rider/deliveries/package-uploads` | Reserve optional sender package image |
| POST `/rider/deliveries/quotes` | Server-routed, policy-priced, ten-minute quote |
| POST `/rider/deliveries` | Book `{quoteId}`; atomic marker, trip and outbox |
| GET `/rider/deliveries` | Latest 50 snapshots; `?before=<last id>` for older pages |
| GET `/rider/deliveries/:deliveryID` | Authoritative snapshot, receipt/payment/refund context |
| PUT `/rider/deliveries/:deliveryID/details` | Versioned contacts, landmarks, instructions; unclaimed scheduled time change |
| POST `/rider/deliveries/:deliveryID/actions` | Cancel before custody, or record an issue |
| POST `/rider/deliveries/:deliveryID/payment/checkout` | `{confirmed:true}`; verified provider checkout |
| POST `/rider/deliveries/:deliveryID/payment/refresh` | Independently verify persisted payment reference |
| PUT `/rider/deliveries/:deliveryID/refund-destination` | Provider-verified bank destination for an existing refund |
| POST `/rider/deliveries/:deliveryID/rating` | Existing completed-trip rating/trust pipeline |
| GET `/driver/trips/active-jobs` | All active ride/delivery jobs for the authenticated partner |
| GET `/driver/deliveries` | Assigned/claimed history, same pagination |
| GET `/driver/deliveries/:deliveryID` | Partner snapshot; future claims omit private contact/navigation details |
| POST `/driver/deliveries/:deliveryID/actions` | Arrive, collect, deliver, start return, return, report issue |
| POST `/driver/deliveries/:deliveryID/uploads` | Reserve phase-specific private custody image |
| GET `/rider/deliveries/:deliveryID/package-photo` | Sender's verified package image |
| GET `/driver/deliveries/:deliveryID/package-photo` | Authorized offered/claimed/assigned partner's package image |
| GET `/deliveries/:deliveryID/proofs/:uploadID` | Consumed custody proof, sender/assigned partner only |
| POST `/deliveries/:deliveryID/codes` | Send phase code to its stored authorized phone |
| POST `/deliveries/:deliveryID/codes/reset` | Authorized owner/recipient resets locked code; SMS is a separate request |
| GET `/recipient/deliveries/:deliveryID` | Current verified recipient phone only; no sender private code |
| POST `/recipient/deliveries/:deliveryID/requests` | Record instructions/alternative receiver/reschedule/problem for support; does not silently apply changes |
| GET `/delivery-tracking` | Minimal public stage/timing, `Authorization: Bearer <trackingToken>` |
| GET/POST `/driver/deliveries/routes` | List/create declared future local journeys |
| DELETE `/driver/deliveries/routes/:routeID` | Cancel own unclaimed route with revision |
| GET `/driver/deliveries/scheduled?routeId=...` | Compatible future offers, no exact contacts |
| POST `/driver/deliveries/:deliveryID/claim` | Atomic versioned route-compatible claim |
| POST `/driver/deliveries/:deliveryID/release-claim` | Release own claim before matching cutoff |
| GET/PUT `/admin/pricing/logistics` | Immutable commercial policy versions; finance permission, CSRF on write |
| GET `/admin/deliveries` and `/:deliveryID` | Staff operations, issues, proofs and action history; trips permission |
| GET `/admin/deliveries/:deliveryID/package-photo` | Staff package photo read |
| GET `/admin/deliveries/:deliveryID/proofs/:uploadID` | Private short-lived proof read |
| POST `/admin/deliveries/:deliveryID/issues/:issueID/resolve` | Audited support resolution, CSRF |
| POST `/admin/deliveries/:deliveryID/refunds` | Finance-authorized refund reservation after custody ends, CSRF |

Staff delivery details include addresses and package context; full phone numbers
require the existing support-contact permission.

Previously implemented `/driver/logistics-profile`, `/driver/logistics-eligibility`
and Admin logistics requirement/review routes remain authoritative for onboarding.

## Payloads and states

`Draft` in `model.go` is the strict quote schema. Pickup/dropoff are
`{latitude, longitude, address, landmark}`. Required fields include sender and
recipient names/phones, `size` (envelope/small/medium/large), integer
`weightGrams`, `contents`, `permitted:true`, `service` (express/scheduled),
`paymentMethod` (prepaid/cash_on_delivery/transfer_on_delivery). Scheduled drafts
include a future `pickupAt`; optional fields are `photoId`, `instructions`,
`fragile`, and `declaredValueKobo`. Declared value does not create insurance cover.
Quote returns integer `fareKobo`, `currency:NGN`, expiry, policy version and the
prepaid return refund amount. No client-supplied fare is accepted.

A snapshot `revision` combines trip and delivery revisions, including acceptance.
Actions require UUID `requestId`, current `expectedRevision`, and `action`.
Use `arrive`, `collect`, `deliver`, `start_return`, `return`, `cancel`, `issue`.
Custody transitions additionally require six-digit `code` and verified `uploadId`.
Delivery with direct payment requires exact `collectedKobo`; this records partner
assertion rather than provider/bank verification. Return requires a reason when
started, and fresh return proof/code when handed back. Issues require `reason`.

States: `awaiting_payment`, `scheduled`, `searching`, `assigned` (derived after
acceptance), `collected`, `returning`, `returned`, `delivered`, `cancelled`,
`expired`. The frontend must handle `awaiting_payment` when it is wired. The current Driver
preview code field is four digits; its input limit and validation must accept the
API's six-digit handover codes during wiring.
Snapshots expose pickup/return codes to the sender only at the relevant stage.
Delivery codes are only sent to the current verified recipient's stored phone.
Five failed code attempts lock that phase durably. Reset is participant-authorized,
versioned and audited; code requests have a shared per-phone cooldown/budget.

Upload request: `{phase,contentType,sizeBytes}` (`phase` omitted for package
photos). Supported images are JPEG/PNG, maximum 8 MiB and 40 million decoded
pixels. Upload the exact reserved bytes through returned PUT URL/headers before
submitting. Bytes are decoded and frozen under a separate private key, preventing
an outstanding PUT URL from replacing accepted proof. Signed reads last two
minutes. Codes, bank numbers and tracking capabilities are not put in event data.
Bank numbers/codes are not returned by snapshots; numbers are encrypted at rest.

Scheduled claims use an approved partner's declared local route, pickup within
its declared time interval, endpoints within 1.5 km of the route and forward
pickup/drop-off ordering. Partners manage overlapping delivery claims themselves. Passenger reservations retain their existing passenger-only overlap guard. Claims do not bypass fresh socket/GPS/balance checks at dispatch.
A published scheduled policy must allow at least 24 hours of advance notice so
the 12-hour claim cutoff is reachable (the supplied design uses 72 hours).
The existing maintenance task notifies compatible partners, dispatches claimed
jobs 15 minutes before pickup, expires unclaimed jobs at their cutoff, and
creates refunds where verified prepaid money exists. No arbitrary driver fallback
is allowed for same-direction claims. Switching an expired scheduled booking to
Express means explicitly quoting/booking a new delivery; the old prepaid booking
retains its full-refund claim, with no silent surcharge or money transfer.

## Money and recovery

Checkout references are stable per delivery, initialization uses a persisted
lease, and uncertain initialization recovers the same provider reference.
Callbacks and background reconciliation verify exact reference, transaction,
currency and amount independently. Late payment after cancellation creates a
refund and cannot restart matching. Custody completion accrues earnings once.
Prepaid earnings credit the existing Operating Balance only after handover;
direct collection records the partner assertion. The current contract retains
HeyGo's zero commission, enforced in the policy API and database. Neither is a bank payout.
Prepaid returns apply the frozen, disclosed return earning proportion; direct
returns create no new collection charge or unfunded return earnings.

Cancellation/unfulfilled matching refunds are full. Return refunds retain only
the frozen return earning share. Finance may reserve a post-delivery refund for
an issue without silently reversing partner earnings. A verified bank destination
is required for this provider's refund API. An ambiguous initiation is queried by
its original reference, never blindly re-issued. Completion requires matching
provider evidence; processing/failed/review are retained. The existing provider
adapter's NGN100 minimum sends smaller claims to finance review rather than
changing the refund amount or reporting success.

Recovery runs inside the mounted gateway scheduled-maintenance task and payment
reconciliation/drain task, including pull-mode development. Generic passenger
start/arrival/complete/cancel and route amendment/no-show paths cannot bypass
delivery custody. Offers and active/history projections carry delivery metadata.
Existing passenger approval and styling are unchanged.

## Verification boundary

Use the disposable local database with `TEST_DATABASE_URL`; Monnify integration
fixtures use controlled provider responses and do not move real money or send SMS.
No production migration, configuration, approval, deployment or app wiring is
implied by passing these tests. Real provider/SMS, signed-in app and device journeys
remain integration/release verification.
