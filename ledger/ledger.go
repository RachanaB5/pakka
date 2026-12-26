// Package ledger is a double entry ledger that survives crashes and never does a
// payment twice.
//
// One goroutine owns the books. It takes whatever requests are waiting, checks and
// applies them in order, writes them all to the log, forces the log to disk once,
// and only then answers. That single disk write per batch is what makes it fast,
// and answering only after it is what makes it safe.
package ledger

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

var (
	// ErrClosed is returned after Close.
	ErrClosed = errors.New("ledger is closed")
	// ErrBroken is returned once a disk write has failed. After a failed sync nobody can
	// know what reached the disk, so the only safe step is to stop and replay the log.
	ErrBroken = errors.New("a disk write failed, restart to recover")
)

// Options tunes a ledger. The zero value is right for real use.
type Options struct {
	MaxBatch int              // most requests per disk write. 0 means 1024
	Now      func() time.Time // for tests
}

// Result is the answer to one command.
type Result struct {
	Entry  Entry `json:"entry"`
	Replay bool  `json:"replay"` // true if this key was already done and nothing new happened
}

type request struct {
	cmd    *Command     // a change, or
	read   func(*state) // a read. Reads wait in the same line, so they only see saved data
	result Result
	err    error
	done   chan struct{}
}

// Ledger is safe for use by many goroutines.
type Ledger struct {
	in     chan *request
	quit   chan struct{}
	ended  chan struct{}
	once   sync.Once
	f      file
	s      *state
	opt    Options
	broken bool
	syncs  uint64
	Torn   int // bytes of a half written record cut off when opening
}

// Open replays the log at path, or starts a new one.
func Open(path string, opt Options) (*Ledger, error) {
	s := newState()
	f, torn, err := openLog(path, s.replayBatch)
	if err != nil {
		return nil, err
	}
	l := start(f, s, opt)
	l.Torn = torn
	return l, nil
}

// replayBatch puts one logged batch back into the books, checking the rules again as it goes.
func (s *state) replayBatch(batch []byte) error {
	for line := range bytes.Lines(batch) {
		var e Entry
		if err := json.Unmarshal(line, &e); err != nil {
			return err
		}
		if e.ID != s.last+1 {
			return fmt.Errorf("%w: entry %d follows entry %d", ErrCorrupt, e.ID, s.last)
		}
		if err := s.check(e.Command); err != nil {
			return fmt.Errorf("%w: entry %d breaks the rules: %w", ErrCorrupt, e.ID, err)
		}
		s.apply(e)
	}
	return nil
}

func start(f file, s *state, opt Options) *Ledger {
	if opt.MaxBatch <= 0 {
		opt.MaxBatch = 1024
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	l := &Ledger{in: make(chan *request, 4096), quit: make(chan struct{}), ended: make(chan struct{}), f: f, s: s, opt: opt}
	go l.run()
	return l
}

func (l *Ledger) run() {
	defer close(l.ended)
	batch := make([]*request, 0, l.opt.MaxBatch)
	for {
		batch = batch[:0]
		select {
		case r := <-l.in:
			batch = append(batch, r)
		case <-l.quit:
			for { // answer whoever was already in line
				select {
				case r := <-l.in:
					r.err = ErrClosed
					close(r.done)
				default:
					return
				}
			}
		}
	more:
		for len(batch) < l.opt.MaxBatch {
			select {
			case r := <-l.in:
				batch = append(batch, r)
			default:
				break more
			}
		}
		l.commit(batch)
	}
}

// commit handles one batch: decide, log, sync, answer. In that order, always.
func (l *Ledger) commit(batch []*request) {
	var lines []byte
	if !l.broken {
		for _, r := range batch {
			if r.cmd == nil {
				r.read(l.s)
				continue
			}
			var b []byte
			r.result, b, r.err = l.decide(*r.cmd)
			lines = append(lines, b...)
		}
		if len(lines) > 0 {
			_, err := l.f.Write(appendRecord(nil, lines))
			if err == nil {
				err = l.f.Sync()
			}
			l.syncs++
			l.broken = err != nil
		}
	}
	for _, r := range batch {
		if l.broken {
			r.result, r.err = Result{}, ErrBroken
		}
		close(r.done)
	}
}

func (l *Ledger) decide(c Command) (Result, []byte, error) {
	if old, ok := l.s.keys[c.Key]; ok {
		if old.Command != c {
			return Result{}, nil, ErrKeyReused
		}
		return Result{old, true}, nil, nil
	}
	if err := l.s.check(c); err != nil {
		return Result{}, nil, err
	}
	e := Entry{ID: l.s.last + 1, At: l.opt.Now().UnixMilli(), Command: c}
	line, err := json.Marshal(e)
	if err != nil {
		return Result{}, nil, err
	}
	l.s.apply(e)
	return Result{e, false}, append(line, '\n'), nil
}

func (l *Ledger) send(r *request) error {
	r.done = make(chan struct{})
	select {
	case <-l.quit:
		return ErrClosed
	default:
	}
	select {
	case l.in <- r:
	case <-l.quit:
		return ErrClosed
	}
	select {
	case <-r.done:
		return r.err
	case <-l.ended:
		select { // it may have been answered on the way out
		case <-r.done:
			return r.err
		default:
			return ErrClosed
		}
	}
}

// Do carries out a command. When it returns without an error, the change is on disk.
func (l *Ledger) Do(c Command) (Result, error) {
	r := &request{cmd: &c}
	err := l.send(r)
	return r.result, err
}

// Account returns an account's balances.
func (l *Ledger) Account(name string) (a Account, err error) {
	var missing error
	err = l.send(&request{read: func(s *state) { a, missing = s.view(name) }})
	return a, errors.Join(err, missing)
}

// Entries returns an account's latest entries, newest first.
func (l *Ledger) Entries(name string, limit int) (out []Entry, err error) {
	var missing error
	err = l.send(&request{read: func(s *state) {
		a := s.accounts[name]
		if a == nil {
			missing = ErrNoAccount
			return
		}
		for i := len(a.entries) - 1; i >= 0 && len(out) < limit; i-- {
			out = append(out, s.log[a.entries[i]-1])
		}
	}})
	return out, errors.Join(err, missing)
}

// Audit adds up every balance and checks the rules that must always hold.
func (l *Ledger) Audit() (r Report, err error) {
	err = l.send(&request{read: func(s *state) { r = s.audit() }})
	return r, err
}

// Syncs is how many times the log was forced to disk.
func (l *Ledger) Syncs() (n uint64, err error) {
	err = l.send(&request{read: func(*state) { n = l.syncs }})
	return n, err
}

// Close stops taking requests and closes the log.
func (l *Ledger) Close() error {
	err := ErrClosed
	l.once.Do(func() {
		close(l.quit)
		<-l.ended
		err = l.f.Close()
	})
	return err
}
