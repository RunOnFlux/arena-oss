# Balance, prices and payments

How your studio pays for FluxArena, once it charges: what counts, where you see it, how to top up, and what happens when the
balance is used up. It is for the person who pays and for the developer whose match is refused.

Until FluxArena charges, *Billing › Balance* in the console says so, the API answers `billing_off`, and nothing stops. What
your games use is counted on *Billing › Usage* all the same.

Related: [errors.md](errors.md#paying), [deploy.md](deploy.md), [ai-agents.md](ai-agents.md#what-it-costs).

## In short

- Your studio has **one balance**, in US dollars, for all its games. There are no plans and no subscription.
- You pay in advance. A new studio gets some free credit first, once its creator has confirmed their email.
- What your games use is taken off as they use it. **At zero no new match starts; running matches play on.**
- On the 1st of each month (UTC) there is an invoice for the month before. It is normally paid already, from your balance.

## What costs

| What | Counts |
| --- | --- |
| Game servers | The CPU and memory of a server for the time somebody plays on it, by the second, once however many matches it runs. Waiting servers, checks and matches with nobody in them cost nothing |
| Servers reserved for your game | All the time, also while nobody plays |
| Modules, such as matchmaking, saves, leaderboards, chat and voice | By use: tickets, requests, messages, minutes, stored data |

The prices are on *Billing › Balance*, and `listPrices` in the API. *No price is set yet* means that
none is decided, not that it stays free: what you use until there is one is not charged, also not later.

**When a price changes**, *Prices that change* on that page names the day, and everybody who manages billing gets an email. What
you used before that day costs what it did.

## Your balance

*Billing › Balance* shows what is left to spend and how long it lasts if your games go on as in the last day. It is the sum of:

| Part | |
| --- | --- |
| Free credit | Spent first. The page says until which month each part is good |
| Paid in advance | Your money. It does not expire |
| Still to pay | What an earlier invoice, or a payment your bank took back, left open. The next money you pay goes there first |
| Used and not billed yet | What your games used since the last invoice |

Everybody in your studio with read access sees the balance. Paying, invoices, the card and the billing details take the right to
manage billing. An AI agent can read the balance (`get_billing`) and never pay.

## Paying

In *Billing › Payment*, choose an amount and press *Pay*. You type the card on our payment provider's page, not on ours: we
never see its number. When you come back, the page says whether the payment is confirmed. If it says it is not yet, wait a
moment and press *Look again*; do not pay a second time. If you close the browser too early, nothing is lost: a payment that went
through is in your balance shortly after.

**Automatic charging** keeps your games running without anybody watching. Save a card, then *Turn on*:

- *When my balance is low*: you say below which amount, and how much to charge.
- *On the 1st of each month*: a fixed amount.

You also set the most it may charge in a month. Turning it on or raising an amount asks for your two-step code; lowering it and
turning it off work at once. If your card is declined you get an email, and we try again a few times over the next days before
it turns itself off. If your bank wants you to confirm a charge, the email asks you to top up by hand.

**Refunds.** Credit that you paid for and did not use can be given back within 90 days of the payment. Ask FluxArena. Free
credit cannot.

If a charge looks wrong, ask us before you ask your bank: while a payment is disputed its amount is out of your balance, and
automatic charging, refunds and new reserved servers wait.

## When the balance is low or used up

Those who manage billing get an email when the balance lasts about three days, about one day, and when it is used up.

At zero:

| | |
| --- | --- |
| A new match, of any of your games | Is refused with `out_of_credit`. A matchmaking ticket fails with it at once, and costs nothing |
| Running matches | Play to their end. Players can still join them late |
| Saves, leaderboards, builds, the console | Stay as they are. Nothing is deleted |
| Reserved servers | Stay, and go on costing. You cannot reserve more. End them if you do not need them |

New matches start again as soon as a payment is confirmed. In your game, show players that no match can start now, and do not
ask again in a loop.

This is not the **spending cap**: `spend_cap_reached` means that one game has spent what you allowed it for the day or the month
(*Billing › Usage*). Set a cap so that a bug or a sudden crowd cannot empty the balance.

## Invoices

*Billing › Invoices* has one for each month in which something cost money, and a statement for one in which what was used
cost nothing. Each lists what every game used, its price, and how it was paid. *Print or save as PDF* gives you the
document.

- What is counted late is on the next invoice, with the month it belongs to.
- The sum is rounded down to a whole cent.
- What your invoice says of your company comes from *Billing details* in *Billing › Payment*. It holds from the next invoice, so
  fill it in before the month ends.
- An invoice never changes. If one is wrong, tell us: a credit note corrects it.

## For your code

| Operation | Answers |
| --- | --- |
| `getBillingAccount` | What is left, its parts, and `stopped` |
| `listPrices` | Each meter with its price, and the changes to come |
| `listInvoices`, `getInvoice`, `listPayments`, `getPayment` | With the right to manage billing |

Amounts that end in `Nano` are whole numbers of billionths of a US dollar, so they add up exactly; those that end in `Cents` are
cents. The codes `out_of_credit`, `billing_off` and `payments_unavailable` are in [errors.md](errors.md#paying).
