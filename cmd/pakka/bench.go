package main

import (
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RachanaB5/pakka/ledger"
)

func bench(args []string) error {
	fs := flag.NewFlagSet("bench", flag.ExitOnError)
	n := fs.Int("n", 200000, "transfers for the batched run")
	clients := fs.Int("clients", 256, "payments in flight at once")
	fs.Parse(args)
	dir, err := os.MkdirTemp("", "pakka-bench")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	fmt.Printf("%-28s %12s %10s %10s %14s\n", "every transfer on disk", "per second", "median", "99th", "per disk write")
	// One write per transfer is far slower, so it gets fewer transfers to keep the run short.
	if err := run(filepath.Join(dir, "single"), "one disk write each", min(*n, 3000), *clients, 1); err != nil {
		return err
	}
	return run(filepath.Join(dir, "group"), "batched", *n, *clients, 0)
}

func run(path, label string, n, clients, maxBatch int) error {
	const accounts = 1000
	l, err := ledger.Open(path, ledger.Options{MaxBatch: maxBatch})
	if err != nil {
		return err
	}
	defer l.Close()
	open := []ledger.Command{{Key: "bank", Kind: ledger.KindAccount, Account: "bank", Overdraft: true}}
	for i := range accounts {
		name := fmt.Sprint("acct-", i)
		open = append(open, ledger.Command{Key: name, Kind: ledger.KindAccount, Account: name})
	}
	var wg sync.WaitGroup
	var failed atomic.Value
	do := func(c ledger.Command) {
		if _, err := l.Do(c); err != nil {
			failed.Store(err)
		}
	}
	for _, c := range open {
		wg.Add(1)
		go func() { defer wg.Done(); do(c) }()
	}
	wg.Wait()
	before, _ := l.Syncs()

	took := make([][]time.Duration, clients)
	var ticket atomic.Int64
	began := time.Now()
	for w := range clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := rand.New(rand.NewPCG(uint64(w), 1))
			for {
				i := ticket.Add(1)
				if i > int64(n) {
					return
				}
				t := time.Now()
				do(ledger.Command{Key: fmt.Sprint("t", i), Kind: ledger.KindTransfer, From: "bank", To: fmt.Sprint("acct-", r.IntN(accounts)), Amount: r.Int64N(100000) + 1})
				took[w] = append(took[w], time.Since(t))
			}
		}()
	}
	wg.Wait()
	total := time.Since(began)
	if err, _ := failed.Load().(error); err != nil {
		return err
	}
	after, _ := l.Syncs()
	if r, err := l.Audit(); err != nil || r.Problem != "" {
		return fmt.Errorf("books are wrong: %v %s", err, r.Problem)
	}
	all := slices.Concat(took...)
	slices.Sort(all)
	fmt.Printf("%-28s %12.0f %10v %10v %14.1f\n", label, float64(n)/total.Seconds(),
		all[len(all)/2].Round(10*time.Microsecond), all[len(all)*99/100].Round(10*time.Microsecond), float64(n)/float64(after-before))
	return nil
}
