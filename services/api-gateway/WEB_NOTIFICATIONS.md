# Admin and Heroes web notifications

Notifications are recorded in the source transaction by migration 167. Inserts have unique event keys; retries and repeated state writes do not duplicate an event. There is no historical backfill. Inbox reads are owner-scoped (Heroes) or filtered through the current effective staff permissions (Admin). Reading an event persists independently for each staff member. Category preferences suppress push, not the inbox.

Heroes events: partner approval, first time online, reward qualification, wallet credit (including venue earnings), pending/rejected venue earnings, recorded bank payment, reversal, and payout failure/authorization issues. Existing venue progress and daily goal reminders remain supported. Approval is checked against actual ride or delivery eligibility; pending review is not approval. First-online events do not repeat on each online/offline change. Inbox links open Partners, Venues or Earnings. Push registration and category controls require an authenticated session; signing out or session expiry stops delivery.

Admin events: onboarding signup, partner document submission/resubmission, support case and subsequent customer reply, safety escalation/high severity and SOS, referral/stage reward qualification, pending venue earnings, venue progress, and payout failures/authorization/reconciliation issues. Documents require `drivers.read`, onboarding signups `onboarding.read`, Support `support.read`, Safety/SOS `safety.read`, and financial/Hero events `finance.read`. Existing pending single-referral counts remain visible in the bell. Inbox links open the relevant workspace or financial subsection.

The existing FCM worker rotates between mobile, Heroes and Admin queues. Both browser workers handle data-only messages, validate audience, show a system notification, and constrain notification clicks to their own origin. API reads do not cache notification data. Admin's existing worker still caches only the generic offline page; no authenticated data is cached. Payloads omit documents, bank details and precise location.

Push is opt-in through a user gesture. A granted permission alone is not shown as successful registration. Tokens are refreshed on signed-in startup and removed on explicit opt-out. A shared browser token moves to its latest signed-in owner. Delivery checks the active session, current recipient, token, preferences, and current staff grants immediately before sending. Invalid tokens are removed only if they are still the token that failed. Temporary provider errors retry with exponential backoff (up to eight attempts). Provider acceptance does not prove display or reading. Browser/OS notification settings, offline devices and expired sessions can prevent delivery; the inbox retains events.

## Release and verification

1. Release migration `167_web_notification_events.sql` and the API routes/worker together before releasing clients. Use the normal guarded backend release workflow; do not apply a migration directly to production for this feature.
2. Build and publish Admin and Heroes through their existing shared-hosting artifact workflows. No Rider/Driver client changes are required.
3. Confirm the existing FCM project, credentials/ADC permission and scheduler/worker are active. Admin reuses the existing public Firebase web project and VAPID configuration. No new private credential is added to either frontend.
4. On an actual signed-in browser, enable notifications. On iPhone/iPad, install the site to the Home Screen first. Confirm device registration, close the tab, generate an authorized test event, observe the OS notification, tap it, and verify the destination plus persistent inbox state.
5. Repeat role-change/sign-out/opt-out suppression checks, and verify each browser/device that staff will use. An offline browser may receive a push later within its TTL; background delivery is not a guaranteed emergency channel.

## Local automated checks

- `WEB_NOTIFICATIONS_TEST_DATABASE_URL=... go test ./services/api-gateway/handler -run '^TestWebNotificationEventsAndAccess$' -count=1` against a **disposable** database. It retains immutable reward fixtures.
- `HEROES_TEST_DATABASE_URL=... go test ./services/api-gateway/handler -run '^TestHeroesPushDevicesAndDelivery$' -count=1`.
- Admin: `npm run typecheck`, `npm test`, `npm run build` (use an isolated output directory while reviewing a dirty checkout).
- Heroes: `npm run typecheck`, `npm test`, `npm run build`.

Browser-worker and Firebase registration tests use mocks. They cover audience isolation, click destinations, registration failure, opt-out and sign-out races; they do not establish real browser/provider delivery.
