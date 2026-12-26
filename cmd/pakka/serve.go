package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/RachanaB5/pakka/ledger"
)

func statusOf(err error) int {
	switch {
	case errors.Is(err, ledger.ErrBadRequest), errors.Is(err, ledger.ErrOverflow):
		return http.StatusBadRequest
	case errors.Is(err, ledger.ErrNoAccount), errors.Is(err, ledger.ErrNoHold):
		return http.StatusNotFound
	case errors.Is(err, ledger.ErrExists), errors.Is(err, ledger.ErrKeyReused):
		return http.StatusConflict
	case errors.Is(err, ledger.ErrInsufficient):
		return http.StatusUnprocessableEntity
	}
	return http.StatusServiceUnavailable // the outcome is unknown, so try again with the same key
}

func answer(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(statusOf(err))
		v = map[string]string{"error": err.Error()}
	}
	json.NewEncoder(w).Encode(v)
}

func handler(l *ledger.Ledger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /commands", func(w http.ResponseWriter, r *http.Request) {
		var c ledger.Command
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<14))
		d.DisallowUnknownFields()
		if err := d.Decode(&c); err != nil {
			answer(w, nil, fmt.Errorf("%w: %w", ledger.ErrBadRequest, err))
			return
		}
		res, err := l.Do(c)
		answer(w, res, err)
	})
	mux.HandleFunc("GET /accounts/{name}", func(w http.ResponseWriter, r *http.Request) {
		a, err := l.Account(r.PathValue("name"))
		answer(w, a, err)
	})
	mux.HandleFunc("GET /accounts/{name}/entries", func(w http.ResponseWriter, r *http.Request) {
		e, err := l.Entries(r.PathValue("name"), 100)
		answer(w, e, err)
	})
	mux.HandleFunc("GET /audit", func(w http.ResponseWriter, r *http.Request) {
		a, err := l.Audit()
		answer(w, a, err)
	})
	return mux
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	path := fs.String("log", "pakka.log", "log file")
	addr := fs.String("addr", "127.0.0.1:8080", "address to listen on")
	fs.Parse(args)

	l, err := ledger.Open(*path, ledger.Options{})
	if err != nil {
		return err
	}
	defer l.Close()
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	r, _ := l.Audit()
	fmt.Printf("ready on http://%s, %d entries, %d torn bytes dropped\n", ln.Addr(), r.Entries, l.Torn)

	srv := &http.Server{Handler: handler(l), ReadHeaderTimeout: 5 * time.Second}
	stop, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	go func() {
		<-stop.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	}()
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func check(args []string) error {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	path := fs.String("log", "pakka.log", "log file")
	fs.Parse(args)
	if _, err := os.Stat(*path); err != nil {
		return err
	}
	began := time.Now()
	l, err := ledger.Open(*path, ledger.Options{})
	if err != nil {
		return err
	}
	defer l.Close()
	r, err := l.Audit()
	if err != nil {
		return err
	}
	fmt.Printf("%d entries, %d accounts, %d open holds, balances add up to %d. Replayed in %v\n",
		r.Entries, r.Accounts, r.OpenHolds, r.Sum, time.Since(began).Round(time.Millisecond))
	if r.Problem != "" {
		return errors.New(r.Problem)
	}
	return nil
}
