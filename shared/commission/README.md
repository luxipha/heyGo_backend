# Service commission contract

Policies are immutable and scoped by service and market. Current logistics service
keys are `logistics.express` and `logistics.scheduled`; the policy and reservation
package can be used by other trip-based services without enabling fees for them.

Finance-authorized, CSRF-protected endpoints:
- GET /admin/pricing/commissions
- PUT /admin/pricing/commissions

A write requires the current scope's `version` (0 for a new scope), `service`,
`marketCode`, explicit `enabled`, `commissionBps`,
`cancellationBeforePickupBps`, `returnFareBps`, and a `reason`.
100 basis points = 1%. Writes are audited; a stale version returns 409.
No commercial percentages are seeded. A missing or disabled latest policy blocks
new quotes. Existing quotes/bookings retain their policy ID.

Payment methods are configured by Admin under Pricing > Payment methods. Migration 158
copies the latest rate policies with cash-only methods while retaining historical
versions. An old unbooked quote must be refreshed. Historical prepaid jobs,
provider callbacks and refunds remain supported. New bookings use checkout only
when prepaid is enabled in the current rate policy.
The legacy delivery rate-policy commission/return fields apply only to historical
quotes without a service commission policy.

## Funds and custody

Accepting an Express offer or claiming a scheduled delivery atomically reserves
floor(quoted fare * commissionBps / 10000). Available funds exclude both refund
and other commission reservations. The statutory arrears check also applies.

Negative floor (migration 169): where the market's approved Operating Balance
policy allows a negative balance, the hold and its settlement may take the
balance down to -maximum_negative_kobo (Lagos: -₦2,000), so a new partner can
work before topping up; referral rewards and top-ups repay it first. Matching
only offers a delivery to partners who can cover its commission within that
floor (`driver_commission_coverable`), and partners at or below the floor get
no offers (`driver_balance_eligible`). Without a negative allowance the rule is
unchanged: available >= commission. Beyond the floor, acceptance is rejected;
it does not create debt. Repeated acceptance does not duplicate a hold.

Before pickup, cancellation releases the hold in full. The policy explicitly
requires cancellationBeforePickupBps=0 for this launch. Ordinary cancellation
after collection is unavailable: custody must finish through delivery or return.

On delivery, the customer pays the rider the quoted fare directly. On return,
the sender pays floor(quoted fare * returnFareBps / 10000), as disclosed before
booking. The same commission percentage applies to that return fare, and the
unused hold is released. A zero return percentage means no cash or earnings on
return. There is no prepaid refund split for these cash jobs. Positive collection
must be explicitly acknowledged with proof/code before custody completes.
Collection acknowledgement is a rider assertion, not bank verification.

The generic Reserve helper supports funded increases or releases if a future
service changes its fare. Settle deducts the actual fee and releases the hold
atomically, and rejects an increase beyond the market floor.
Current delivery fares are fixed to the quote; this change adds no repricing UI.
All other Operating Balance debits are prevented from spending held funds.

## Validation

Disposable PostgreSQL tests cover actual dispatch/acceptance with insufficient
funds, reservation idempotency, competing jobs, funded/unfunded hold changes,
cash return collection, commission deduction, before-pickup release, and legacy
prepaid settlement. HTTP tests cover finance authorization, CSRF and stale
policy writes. These are local checks, not deployed or phone evidence.

Before launch: configure approved operational-balance policies plus explicit
commission/return rates for each enabled logistics service and market, deploy
the migrations/backend and matching Rider/Driver builds, then retest on devices.


## Dynamic payment availability

Finance staff can edit supported payment methods under Pricing > Payment methods
for each existing logistics rate policy (market, service and package size).
The control preserves prices and other rate fields, requires an audit reason,
and uses optimistic version checks. At least one method must remain enabled.
Cash is the launch configuration; prepaid and direct transfer can be enabled
later without an app update once their operational validation is complete.

Before quoting, Rider calls POST /rider/deliveries/payment-options with the
booking details. It retains an allowed selection or selects another supported
method and shows it on Check and book. A concurrent policy change can still
invalidate the quote and require refreshing. Existing booked jobs keep their
original payment method and commission terms.

New prepaid bookings snapshot the reusable commission policy but do not reserve
commission from the logistics rider's Operating Balance. Verified settlement
credits net earnings; return refunds use the snapshotted return fare percentage.
Direct cash and transfer bookings reserve and settle commission from Operating
Balance. Wallet is not implemented. Unknown future method codes are ignored by
older clients when a supported option is available; a wholly new method needs
its client/backend integration shipped before it can be enabled.
