# Pakka

A payments ledger in Go that never pays twice and never forgets a payment, even when its server is killed halfway through one.

*Pakka* is Hindi for sure, settled, done properly.

No dependencies outside the Go standard library.

## Why

A phone on bad signal sends a payment and hears nothing back. Did it go through? If the app tries again, the customer may be charged twice. If it does not, the shop may never be paid. The usual code, `if balance >= amount { balance -= amount }`, gets this wrong, and also breaks when two payments arrive together or the power goes out.

## What happens when I try to break it

`pakka crash` starts the real server, sends it payments from 32 clients, and kills it with `SIGKILL` at random moments. A client that hears nothing sends the same payment again, like a phone would. At the end it adds up what the clients were promised and compares it with the log.

| One run, 26 seconds, Apple M1 | |
|---|---|
| Times the server was killed | 101 |
| Payments confirmed | 66,197 |
| Payments that had to be sent again | 3,104 |
| Would have been charged twice without the key | 1,595 |
| Payments missing or doubled | **0** |

`pakka bench` measures speed. Every transfer is on disk before anybody is told it worked.

| 256 payments in flight, Apple M1 | Per second | Median | 99th percentile |
|---|---|---|---|
| One disk write each | 260 | 980 ms | 1,030 ms |
| Batched | 26,200 | 9.9 ms | 19.7 ms |

That is about 100 times faster, with the same promise. On a Mac, Go asks the drive itself to flush (`F_FULLFSYNC`), so these are real disk writes. A server with another drive will give other numbers.

## How it works

1. **One goroutine owns the books.** Requests wait in one line, so two payments can never read the same balance.
2. **It takes everyone who is waiting.** It checks and applies them in order, writes them as one record, and flushes the disk once. This is group commit, the same idea databases use.
3. **It answers only after the flush.** Reads wait in the same line, so nobody ever sees money that might not be saved.
4. **Every request carries a key.** The same key with the same request gets the first answer again. The same key with a different request is refused.
5. **The log is the only truth.** Balances are rebuilt from it on every start, through the same function that handles live payments.

Each record has a length and a CRC32C checksum. A half written record at the end is cut off, since nobody was ever told it worked. A damaged record with good ones after it means lost history, so the ledger refuses to start.

If a disk flush fails, the ledger stops. After a failed `fsync` you cannot know what was saved, so carrying on would be a guess.

Money is a whole number of paise. There are no floats. Every transfer takes from one account exactly what it gives to another, so all the balances always add up to zero.

## Try it

You need Go 1.24 or newer.

```bash
go run ./cmd/pakka serve
```

```bash
curl -X POST localhost:8080/commands -d '{"key":"1","kind":"account","account":"bank","overdraft":true}'
curl -X POST localhost:8080/commands -d '{"key":"2","kind":"account","account":"asha"}'
curl -X POST localhost:8080/commands -d '{"key":"3","kind":"transfer","from":"bank","to":"asha","amount":50000}'
curl localhost:8080/accounts/asha
curl localhost:8080/audit
```

There are five kinds of command: `account`, `transfer`, `hold`, `capture` and `release`. A hold sets money aside, the way a cab app does before a ride, and a capture can take less than was held.

```bash
go test -race ./...        # the tests
go run ./cmd/pakka crash   # kill it 51 times
go run ./cmd/pakka bench   # measure it
```

The page in [`demo/`](demo/index.html) acts out the same failures in a browser.

## Tests

* **A crash at every byte.** The log is cut at each byte in turn. Whatever is left must open with books that add up.
* **A flipped bit in every byte** before the last record must be noticed.
* **500 payments at once** from a balance that covers 100. Exactly 100 go through.
* **One key sent 200 times at once.** The money moves once.
* **Random traffic** against a tiny model that is easy to check by eye, then the log is replayed and must give the same books.
* **A disk that fails.** The ledger must stop.

## Limits

* It is one server with one disk. If the disk is lost, so are the books. Copying the log to other machines, for example with Raft, is the next step.
* The whole ledger lives in memory and the log is replayed from the start, so a very long history means a slow start. Snapshots would fix that.
* `SIGKILL` stops the process, not the machine. Power cuts are covered by the test that cuts the log, not by pulling a real plug.
* Damage inside the very last record looks the same as a half written one, so it is cut off.
* There is no login on the API, and no currency other than rupees. It has never handled real money.
