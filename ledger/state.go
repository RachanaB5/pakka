package ledger

import (
	"errors"
	"fmt"
	"math"
	"unicode/utf8"
)

// Money is always a whole number of paise. There is no float anywhere.

// Kind says what a log record did.
type Kind string

const (
	KindAccount  Kind = "account"  // opened an account
	KindTransfer Kind = "transfer" // moved money
	KindHold     Kind = "hold"     // set money aside
	KindCapture  Kind = "capture"  // turned a hold into a transfer
	KindRelease  Kind = "release"  // gave held money back
)

// Command is one request to change the books. Key is chosen by the caller, and
// sending the same command with the same key again never does the work twice.
type Command struct {
	Key       string `json:"key"`
	Kind      Kind   `json:"kind"`
	Account   string `json:"account,omitempty"`   // KindAccount: the new account
	Overdraft bool   `json:"overdraft,omitempty"` // KindAccount: may go below zero, for the outside world
	From      string `json:"from,omitempty"`
	To        string `json:"to,omitempty"`
	Amount    int64  `json:"amount,omitempty"` // paise. KindCapture: 0 captures the whole hold
	Hold      uint64 `json:"hold,omitempty"`   // KindCapture, KindRelease: the hold's id
}

// Entry is a command that was accepted. Its ID is its place in the log.
type Entry struct {
	ID uint64 `json:"id"`
	At int64  `json:"at"` // unix milliseconds
	Command
}

// Account is what a caller sees. Available is what can still be spent.
type Account struct {
	Name      string `json:"name"`
	Balance   int64  `json:"balance"`
	Held      int64  `json:"held"`
	Available int64  `json:"available"`
	Overdraft bool   `json:"overdraft"`
}

// Reasons a command is refused. A refused command changes nothing and is not logged.
var (
	ErrBadRequest   = errors.New("bad request")
	ErrNoAccount    = errors.New("no such account")
	ErrExists       = errors.New("account already exists")
	ErrInsufficient = errors.New("not enough money available")
	ErrNoHold       = errors.New("no open hold with that id")
	ErrKeyReused    = errors.New("this key was already used for a different request")
	ErrOverflow     = errors.New("amount is too large")
)

type account struct {
	balance, held int64
	overdraft     bool
	entries       []uint64
}

type hold struct {
	from, to string
	amount   int64
}

type state struct {
	last     uint64
	accounts map[string]*account
	holds    map[uint64]hold
	keys     map[string]Entry
	log      []Entry
}

func newState() *state {
	return &state{accounts: map[string]*account{}, holds: map[uint64]hold{}, keys: map[string]Entry{}}
}

func bad(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrBadRequest, fmt.Sprintf(format, a...))
}

// check decides if a command is allowed right now. It never changes anything.
func (s *state) check(c Command) error {
	if !validName(c.Key) {
		return bad("key must be 1 to 200 bytes of UTF-8")
	}
	switch c.Kind {
	case KindAccount:
		if !validName(c.Account) {
			return bad("account must be 1 to 200 bytes of UTF-8")
		}
		if s.accounts[c.Account] != nil {
			return ErrExists
		}
		return nil
	case KindTransfer, KindHold:
		if c.Amount <= 0 {
			return bad("amount must be above zero")
		}
		if c.From == c.To {
			return bad("from and to must differ")
		}
		from, to := s.accounts[c.From], s.accounts[c.To]
		if from == nil || to == nil {
			return ErrNoAccount
		}
		return s.canMove(from, to, c.Amount, 0)
	case KindCapture:
		h, ok := s.holds[c.Hold]
		if !ok {
			return ErrNoHold
		}
		if c.Amount < 0 || c.Amount > h.amount {
			return bad("capture must be between 1 paisa and the held amount")
		}
		return s.canMove(s.accounts[h.from], s.accounts[h.to], captured(c, h), h.amount)
	case KindRelease:
		if _, ok := s.holds[c.Hold]; !ok {
			return ErrNoHold
		}
		return nil
	}
	return bad("unknown kind %q", c.Kind)
}

// validName keeps out text that JSON would quietly change on its way to the log.
func validName(s string) bool {
	return s != "" && len(s) <= 200 && utf8.ValidString(s)
}

func captured(c Command, h hold) int64 {
	if c.Amount == 0 {
		return h.amount
	}
	return c.Amount
}

// canMove checks funds and that no sum can overflow. freed is held money the move gives back first.
func (s *state) canMove(from, to *account, amount, freed int64) error {
	if amount > math.MaxInt64/4 || to.balance > math.MaxInt64/4 || from.balance < -math.MaxInt64/4 || from.held > math.MaxInt64/4 {
		return ErrOverflow
	}
	if !from.overdraft && from.balance-from.held+freed < amount {
		return ErrInsufficient
	}
	return nil
}

// apply records an entry that check already allowed. Live traffic and replay after a
// crash both come through here, so they cannot disagree.
func (s *state) apply(e Entry) {
	touch := func(names ...string) {
		for _, n := range names {
			s.accounts[n].entries = append(s.accounts[n].entries, e.ID)
		}
	}
	switch e.Kind {
	case KindAccount:
		s.accounts[e.Account] = &account{overdraft: e.Overdraft}
	case KindTransfer:
		s.accounts[e.From].balance -= e.Amount
		s.accounts[e.To].balance += e.Amount
		touch(e.From, e.To)
	case KindHold:
		s.accounts[e.From].held += e.Amount
		s.holds[e.ID] = hold{e.From, e.To, e.Amount}
		touch(e.From)
	case KindCapture:
		h := s.holds[e.Hold]
		s.accounts[h.from].held -= h.amount
		s.accounts[h.from].balance -= captured(e.Command, h)
		s.accounts[h.to].balance += captured(e.Command, h)
		delete(s.holds, e.Hold)
		touch(h.from, h.to)
	case KindRelease:
		h := s.holds[e.Hold]
		s.accounts[h.from].held -= h.amount
		delete(s.holds, e.Hold)
		touch(h.from)
	}
	s.last = e.ID
	s.keys[e.Key] = e
	s.log = append(s.log, e)
}

func (s *state) view(name string) (Account, error) {
	a := s.accounts[name]
	if a == nil {
		return Account{}, ErrNoAccount
	}
	return Account{name, a.balance, a.held, a.balance - a.held, a.overdraft}, nil
}

// Report is the result of checking the books from first principles.
type Report struct {
	Accounts  int    `json:"accounts"`
	Entries   uint64 `json:"entries"`
	OpenHolds int    `json:"openHolds"`
	Sum       int64  `json:"sum"` // of every balance. Must be zero
	Problem   string `json:"problem,omitempty"`
}

// audit adds up the books and looks for anything that must never happen.
func (s *state) audit() Report {
	r := Report{Accounts: len(s.accounts), Entries: s.last, OpenHolds: len(s.holds)}
	held := map[string]int64{}
	for _, h := range s.holds {
		held[h.from] += h.amount
	}
	for name, a := range s.accounts {
		r.Sum += a.balance
		switch {
		case a.held != held[name]:
			r.Problem = fmt.Sprintf("%s holds %d but its open holds add up to %d", name, a.held, held[name])
		case !a.overdraft && a.balance-a.held < 0:
			r.Problem = fmt.Sprintf("%s is below zero", name)
		}
	}
	if r.Sum != 0 {
		r.Problem = fmt.Sprintf("balances add up to %d, not zero", r.Sum)
	}
	return r
}
