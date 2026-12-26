package ledger

import (
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
)

func open(t testing.TB, path string) *Ledger {
	t.Helper()
	l, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

func must(t testing.TB, l *Ledger, c Command) Entry {
	t.Helper()
	r, err := l.Do(c)
	if err != nil {
		t.Fatalf("%+v: %v", c, err)
	}
	return r.Entry
}

func wantErr(t testing.TB, l *Ledger, c Command, want error) {
	t.Helper()
	if _, err := l.Do(c); !errors.Is(err, want) {
		t.Fatalf("%+v: got %v, want %v", c, err, want)
	}
}

func balance(t testing.TB, l *Ledger, name string) Account {
	t.Helper()
	a, err := l.Account(name)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// shop opens asha with 1,000 rupees, a shop, and the bank the money came from.
func shop(t testing.TB, l *Ledger) {
	must(t, l, Command{Key: "a1", Kind: KindAccount, Account: "bank", Overdraft: true})
	must(t, l, Command{Key: "a2", Kind: KindAccount, Account: "asha"})
	must(t, l, Command{Key: "a3", Kind: KindAccount, Account: "shop"})
	must(t, l, Command{Key: "a4", Kind: KindTransfer, From: "bank", To: "asha", Amount: 100000})
}

func TestTransferMovesMoneyOnce(t *testing.T) {
	l := open(t, filepath.Join(t.TempDir(), "log"))
	shop(t, l)
	pay := Command{Key: "pay-1", Kind: KindTransfer, From: "asha", To: "shop", Amount: 50000}
	first := must(t, l, pay)
	again, err := l.Do(pay)
	if err != nil || !again.Replay || again.Entry != first {
		t.Fatalf("the second try should return the first answer, got %+v %v", again, err)
	}
	if a := balance(t, l, "asha"); a.Balance != 50000 {
		t.Fatalf("charged twice: %+v", a)
	}
	pay.Amount = 60000
	wantErr(t, l, pay, ErrKeyReused)
}

func TestRefusals(t *testing.T) {
	l := open(t, filepath.Join(t.TempDir(), "log"))
	shop(t, l)
	before, _ := l.Audit()
	for _, c := range []struct {
		cmd  Command
		want error
	}{
		{Command{Kind: KindTransfer, From: "asha", To: "shop", Amount: 1}, ErrBadRequest},
		{Command{Key: "\xff", Kind: KindTransfer, From: "asha", To: "shop", Amount: 1}, ErrBadRequest},
		{Command{Key: "x", Kind: KindTransfer, From: "asha", To: "shop", Amount: 0}, ErrBadRequest},
		{Command{Key: "x", Kind: KindTransfer, From: "asha", To: "shop", Amount: -5}, ErrBadRequest},
		{Command{Key: "x", Kind: KindTransfer, From: "asha", To: "asha", Amount: 5}, ErrBadRequest},
		{Command{Key: "x", Kind: KindTransfer, From: "asha", To: "nobody", Amount: 5}, ErrNoAccount},
		{Command{Key: "x", Kind: KindTransfer, From: "asha", To: "shop", Amount: 100001}, ErrInsufficient},
		{Command{Key: "x", Kind: KindTransfer, From: "bank", To: "shop", Amount: math.MaxInt64}, ErrOverflow},
		{Command{Key: "x", Kind: KindAccount, Account: "asha"}, ErrExists},
		{Command{Key: "x", Kind: KindCapture, Hold: 99}, ErrNoHold},
		{Command{Key: "x", Kind: "steal"}, ErrBadRequest},
	} {
		wantErr(t, l, c.cmd, c.want)
	}
	if after, _ := l.Audit(); after != before {
		t.Fatalf("a refused command changed the books: %+v then %+v", before, after)
	}
}

func TestHolds(t *testing.T) {
	l := open(t, filepath.Join(t.TempDir(), "log"))
	shop(t, l)
	h := must(t, l, Command{Key: "h1", Kind: KindHold, From: "asha", To: "shop", Amount: 80000})
	if a := balance(t, l, "asha"); a.Balance != 100000 || a.Available != 20000 {
		t.Fatalf("held money should stay in the balance but not be spendable: %+v", a)
	}
	wantErr(t, l, Command{Key: "p", Kind: KindTransfer, From: "asha", To: "shop", Amount: 20001}, ErrInsufficient)
	wantErr(t, l, Command{Key: "c0", Kind: KindCapture, Hold: h.ID, Amount: 80001}, ErrBadRequest)
	must(t, l, Command{Key: "c1", Kind: KindCapture, Hold: h.ID, Amount: 75000}) // the ride cost less
	wantErr(t, l, Command{Key: "c2", Kind: KindCapture, Hold: h.ID}, ErrNoHold)
	if a, s := balance(t, l, "asha"), balance(t, l, "shop"); a.Available != 25000 || a.Held != 0 || s.Balance != 75000 {
		t.Fatalf("after capture: %+v %+v", a, s)
	}
	h = must(t, l, Command{Key: "h2", Kind: KindHold, From: "asha", To: "shop", Amount: 25000})
	must(t, l, Command{Key: "r1", Kind: KindRelease, Hold: h.ID})
	if a := balance(t, l, "asha"); a.Available != 25000 {
		t.Fatalf("after release: %+v", a)
	}
}

// The race everybody gets wrong: many payments at once from a balance that covers only some.
func TestNoOverspendWhenEveryoneAsksAtOnce(t *testing.T) {
	l := open(t, filepath.Join(t.TempDir(), "log"))
	shop(t, l)
	var wg sync.WaitGroup
	var mu sync.Mutex
	paid := 0
	for i := range 500 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := l.Do(Command{Key: fmt.Sprint("p", i), Kind: KindTransfer, From: "asha", To: "shop", Amount: 1000})
			if err == nil {
				mu.Lock()
				paid++
				mu.Unlock()
			} else if !errors.Is(err, ErrInsufficient) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if paid != 100 || balance(t, l, "asha").Balance != 0 {
		t.Fatalf("%d payments went through, want exactly 100", paid)
	}
}

func TestSameKeyFromManyPhonesAtOnce(t *testing.T) {
	l := open(t, filepath.Join(t.TempDir(), "log"))
	shop(t, l)
	var wg sync.WaitGroup
	for range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := l.Do(Command{Key: "tap", Kind: KindTransfer, From: "asha", To: "shop", Amount: 1000}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if s := balance(t, l, "shop"); s.Balance != 1000 {
		t.Fatalf("200 taps moved %d paise, want 1000", s.Balance)
	}
}

// Cut the log at every single byte. Whatever is left must open, and must equal the books
// as they were after some whole number of batches.
func TestCrashAtEveryByte(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	l := open(t, path)
	shop(t, l)
	h := must(t, l, Command{Key: "h", Kind: KindHold, From: "asha", To: "shop", Amount: 500})
	must(t, l, Command{Key: "c", Kind: KindCapture, Hold: h.ID, Amount: 300})
	must(t, l, Command{Key: "p", Kind: KindTransfer, From: "asha", To: "shop", Amount: 700})
	l.Close()
	whole, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[uint64]bool{}
	for cut := range len(whole) + 1 {
		p := filepath.Join(t.TempDir(), "cut")
		if err := os.WriteFile(p, whole[:cut], 0o600); err != nil {
			t.Fatal(err)
		}
		s := newState()
		good, err := replay(whole[:cut], s.replayBatch)
		if err != nil {
			t.Fatalf("cut at %d: %v", cut, err)
		}
		if r := s.audit(); r.Problem != "" {
			t.Fatalf("cut at %d: %s", cut, r.Problem)
		}
		seen[s.last] = true
		if cut%37 == 0 { // the full path through the disk is slower, so sample it
			l := open(t, p)
			if l.Torn != cut-good {
				t.Fatalf("cut at %d: dropped %d bytes, want %d", cut, l.Torn, cut-good)
			}
			must(t, l, Command{Key: "after", Kind: KindAccount, Account: "new"})
			l.Close()
			if again := open(t, p); again.Torn != 0 {
				t.Fatal("a repaired log should open clean")
			}
		}
	}
	if len(seen) != 8 { // nothing, then after each of 7 entries
		t.Fatalf("saw %d different states, want 8", len(seen))
	}
}

func TestDamageInTheMiddleIsNeverIgnored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	l := open(t, path)
	shop(t, l)
	l.Close()
	whole, _ := os.ReadFile(path)
	lastSize := 0
	for at := 0; at < len(whole); {
		_, n, _ := next(whole[at:])
		lastSize = n
		at += n
	}
	for at := range len(whole) - lastSize {
		b := append([]byte(nil), whole...)
		b[at] ^= 0x40
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(path, Options{}); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("flipped a bit in byte %d and got %v", at, err)
		}
	}
}

type brokenDisk struct{ failAt, writes int }

func (d *brokenDisk) Write(b []byte) (int, error) { return len(b), nil }
func (d *brokenDisk) Close() error                { return nil }
func (d *brokenDisk) Sync() error {
	if d.writes++; d.writes >= d.failAt {
		return errors.New("disk is gone")
	}
	return nil
}

func TestStopsAfterTheDiskFails(t *testing.T) {
	l := start(&brokenDisk{failAt: 2}, newState(), Options{})
	defer l.Close()
	must(t, l, Command{Key: "1", Kind: KindAccount, Account: "a"})
	wantErr(t, l, Command{Key: "2", Kind: KindAccount, Account: "b"}, ErrBroken)
	wantErr(t, l, Command{Key: "3", Kind: KindAccount, Account: "c"}, ErrBroken)
	if _, err := l.Account("b"); !errors.Is(err, ErrBroken) {
		t.Fatalf("must not show money that may not be saved, got %v", err)
	}
}

// Random traffic against a tiny, obviously correct model.
func TestRandomTrafficMatchesASimpleModel(t *testing.T) {
	for seed := range uint64(30) {
		r := rand.New(rand.NewPCG(seed, 7))
		path := filepath.Join(t.TempDir(), "log")
		l := open(t, path)
		names := []string{"bank", "a", "b", "c", "d"}
		have, held := map[string]int64{}, map[string]int64{}
		type openHold struct {
			from, to string
			amount   int64
		}
		holds := map[uint64]openHold{}
		for _, n := range names {
			must(t, l, Command{Key: "open-" + n, Kind: KindAccount, Account: n, Overdraft: n == "bank"})
		}
		for i := range 60 {
			from, to, amt := names[r.IntN(5)], names[r.IntN(5)], r.Int64N(1000)+1
			c := Command{Key: fmt.Sprint(i), From: from, To: to, Amount: amt}
			ok := from != to && (from == "bank" || have[from]-held[from] >= amt)
			switch k := r.IntN(4); {
			case k <= 1:
				c.Kind = KindTransfer
				if ok {
					have[from] -= amt
					have[to] += amt
				}
			case k == 2:
				c.Kind = KindHold
				if ok {
					held[from] += amt
				}
			default:
				var id uint64
				for id = range holds {
					break
				}
				h, found := holds[id]
				c = Command{Key: c.Key, Kind: KindRelease, Hold: id}
				if r.IntN(2) == 0 {
					c.Kind = KindCapture
				}
				if ok = found; ok {
					held[h.from] -= h.amount
					if c.Kind == KindCapture {
						have[h.from] -= h.amount
						have[h.to] += h.amount
					}
					delete(holds, id)
				}
			}
			res, err := l.Do(c)
			if (err == nil) != ok {
				t.Fatalf("seed %d step %d %+v: model says %v, ledger says %v", seed, i, c, ok, err)
			}
			if ok && c.Kind == KindHold {
				holds[res.Entry.ID] = openHold{from, to, amt}
			}
		}
		check := func(l *Ledger) {
			for _, n := range names {
				if a := balance(t, l, n); a.Balance != have[n] || a.Held != held[n] {
					t.Fatalf("seed %d: %s has %+v, model has %d held %d", seed, n, a, have[n], held[n])
				}
			}
			if r, _ := l.Audit(); r.Problem != "" {
				t.Fatal(r.Problem)
			}
		}
		check(l)
		live := l.s
		l.Close()
		reopened := open(t, path)
		check(reopened)
		if !reflect.DeepEqual(live, reopened.s) {
			t.Fatalf("seed %d: replaying the log gave different books", seed)
		}
	}
}

func TestClosedLedgerSaysSo(t *testing.T) {
	l := open(t, filepath.Join(t.TempDir(), "log"))
	l.Close()
	wantErr(t, l, Command{Key: "x", Kind: KindAccount, Account: "a"}, ErrClosed)
}
