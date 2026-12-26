package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/RachanaB5/pakka/ledger"
)

// crash starts the real server, sends it payments from many clients, and kills it with
// SIGKILL at random moments. Clients behave like a phone on bad signal: no answer means
// send the same payment again with the same key. At the end every payment must be in the
// books exactly once, whether it was tried once or ten times.
//
// SIGKILL stops the process, not the machine. A power cut is covered by the test that
// cuts the log at every byte, and by asking the drive to flush on every batch.
func crash(args []string) error {
	fs := flag.NewFlagSet("crash", flag.ExitOnError)
	rounds := fs.Int("rounds", 50, "how many times to kill the server")
	clients := fs.Int("clients", 32, "clients paying at once")
	seed := fs.Uint64("seed", 1, "seed for the random numbers")
	fs.Parse(args)

	dir, err := os.MkdirTemp("", "pakka-crash")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "log")
	self, err := os.Executable()
	if err != nil {
		return err
	}

	var mu sync.Mutex
	base, torn := "", 0
	launch := func() (*exec.Cmd, error) {
		cmd := exec.Command(self, "serve", "-log", path, "-addr", "127.0.0.1:0")
		cmd.Stderr = os.Stderr
		out, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		line, err := bufio.NewReader(out).ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("server did not start: %w", errors.Join(err, cmd.Wait()))
		}
		url, _, _ := strings.Cut(strings.TrimPrefix(line, "ready on "), ",")
		mu.Lock()
		defer mu.Unlock()
		base = url
		if !strings.Contains(line, " 0 torn bytes") {
			torn++
		}
		return cmd, nil
	}
	cmd, err := launch()
	if err != nil {
		return err
	}

	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: *clients}}
	// pay sends a command until somebody answers, and says how many tries it took and if
	// the answer was "already done".
	pay := func(ctx context.Context, c ledger.Command) (tries int, replay bool, err error) {
		body, _ := json.Marshal(c)
		for {
			tries++
			mu.Lock()
			url := base
			mu.Unlock()
			res, err := client.Post(url+"/commands", "application/json", bytes.NewReader(body))
			if err == nil {
				b, readErr := io.ReadAll(res.Body)
				res.Body.Close()
				var r ledger.Result
				switch {
				case readErr != nil || res.StatusCode == http.StatusServiceUnavailable:
				case res.StatusCode != http.StatusOK:
					return tries, false, fmt.Errorf("%+v refused: %s", c, b)
				case json.Unmarshal(b, &r) == nil:
					return tries, r.Replay, nil
				}
			}
			select {
			case <-ctx.Done():
				return tries, false, ctx.Err()
			case <-time.After(5 * time.Millisecond):
			}
		}
	}

	setup := []ledger.Command{{Key: "o-bank", Kind: ledger.KindAccount, Account: "bank", Overdraft: true}, {Key: "o-shop", Kind: ledger.KindAccount, Account: "shop"}}
	for _, c := range setup {
		if _, _, err := pay(context.Background(), c); err != nil {
			return err
		}
	}

	type tally struct {
		done, retried, saved int
		sum                  int64
		err                  error
	}
	tallies := make([]tally, *clients)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	began := time.Now()
	for w := range *clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, t := rand.New(rand.NewPCG(*seed, uint64(w))), &tallies[w]
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				c := ledger.Command{Key: fmt.Sprintf("c%d-%d", w, i), Kind: ledger.KindTransfer, From: "bank", To: "shop", Amount: r.Int64N(100000) + 1}
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				tries, replay, err := pay(ctx, c)
				cancel()
				if err != nil {
					t.err = err
					return
				}
				t.done++
				t.sum += c.Amount
				if tries > 1 {
					t.retried++
				}
				if replay {
					t.saved++ // it had been saved before the crash, and only the answer was lost
				}
			}
		}()
	}
	r := rand.New(rand.NewPCG(*seed, 99))
	for range *rounds {
		time.Sleep(time.Duration(50+r.IntN(250)) * time.Millisecond)
		cmd.Process.Kill()
		cmd.Wait()
		if cmd, err = launch(); err != nil {
			return err
		}
	}
	close(stop)
	wg.Wait()
	took := time.Since(began)
	cmd.Process.Kill() // and once more, with nobody waiting
	cmd.Wait()

	var all tally
	for _, t := range tallies {
		all.done, all.retried, all.saved, all.sum = all.done+t.done, all.retried+t.retried, all.saved+t.saved, all.sum+t.sum
		all.err = errors.Join(all.err, t.err)
	}
	if all.err != nil {
		return all.err
	}
	l, err := ledger.Open(path, ledger.Options{})
	if err != nil {
		return err
	}
	defer l.Close()
	rep, err := l.Audit()
	if err != nil {
		return err
	}
	shop, err := l.Account("shop")
	if err != nil {
		return err
	}
	fmt.Printf("%d kills in %.0f s with %d clients\n", *rounds+1, took.Seconds(), *clients)
	fmt.Printf("%d payments confirmed, %d of them had to be sent again\n", all.done, all.retried)
	fmt.Printf("%d would have been paid twice without the key\n", all.saved)
	fmt.Printf("%d restarts found a half written batch and cut it off\n", torn)
	fmt.Printf("clients say %d paise, the ledger says %d. Entries %d, balances add up to %d\n", all.sum, shop.Balance, rep.Entries, rep.Sum)
	if shop.Balance != all.sum || rep.Entries != uint64(all.done+len(setup)) || rep.Problem != "" {
		return fmt.Errorf("the books are wrong. %s", rep.Problem)
	}
	fmt.Println("every payment is there exactly once")
	return nil
}
