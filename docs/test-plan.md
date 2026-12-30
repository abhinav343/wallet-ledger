# Test plan

The cases were written before the code. All 17 pass (31 December 2026).

**Tools:** Go's `testing` package with `-race`, Postman for the API, Selenium for the page.
**Severity:** critical = money is wrong; high = a request fails that should work; medium = a wrong message or code; low = looks.

| # | Case | Expected | Tool | If it fails |
|---|---|---|---|---|
| T1 | Transfer 5,000 paise | Both balances change, entries add to zero | Go | critical |
| T2 | Transfer the whole balance | Works, balance is 0 | Go | high |
| T3 | Transfer one paisa more than the balance | 422, nothing changes | Go, Postman | critical |
| T4 | Amount 0, -1, 1.5, text, missing | 400, nothing changes | Postman | critical |
| T5 | Amount above the largest BIGINT | 400 | Postman | high |
| T6 | From and to the same wallet | 400 | Postman | medium |
| T7 | Wallet that doesn't exist | 404 | Postman | medium |
| T8 | Same request and key twice | Same answer, money moves once | Go, Postman | critical |
| T9 | Same key, 50 requests at once | Money moves once | Go | critical |
| T10 | Same key, different amount | 409 | Postman | critical |
| T11 | No key | 400 | Postman | medium |
| T12 | 100 transfers of 100 paise at once from a wallet holding 5,000 | Exactly 50 work, balance is 0 | Go | critical |
| T13 | A to B and B to A at once, many times | No deadlock, total unchanged | Go | critical |
| T14 | Webhook receiver fails twice, then works | Third try is recorded as delivered | Go | high |
| T15 | Service stops while sending a webhook | The send finishes or is tried again | Go (a stop, and what a crash leaves behind) | high |
| T16 | Send money on the page | New balance is shown | Selenium | high |
| T17 | Press Send twice quickly | Money moves once | Selenium | critical |

**Done when:** every case passes on each push and no critical or high bug is open.

## Added while building

| Case | Why |
|---|---|
| Caller disconnects half way through a transfer | Nothing may be saved, and the same key must still work |
| Balance would pass the largest BIGINT | It is refused; without a check the database error would reach the caller as a 500 |
| Repeat of a refused request, after a top-up | The first answer stays the answer |
| Taking money from the system wallet | It may go below zero, so nobody may spend from it |
| Two copies of the service share the outbox | Each event is sent once |
| Answer to a payment is lost and Send is pressed again | Money moves once |

## Do the tests notice a broken service?

The code was broken on purpose, one change at a time, and the Go tests were run again. Each change was caught.

| Change | Result |
|---|---|
| Don't lock the wallets | T12 fails, and the run then hangs |
| Lock in the wrong order | T13 hangs until the run times out |
| Ignore a repeated key | T8, T9, T10 fail |
| Don't add money to the receiver | T1 and most others fail |
| Cancel sends on shutdown | T15 fails |
| Let two services read the same outbox rows | the shared outbox test fails |

## Bugs found

| Bug | Severity | Found by | Fix |
|---|---|---|---|
| Payment worked but the refresh after it failed: the page showed an error, so a person might pay again | high | code review, then a Selenium test that failed | The page says the money was sent before it refreshes |
| Selenium read the number of the wallet made before | test bug | a failing amount test | It waits for the new wallet's name |
