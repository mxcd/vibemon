// Package state is where vibemon serve keeps what outlives a process: the interface the engine works
// against and the types that cross it. Files implement it for one process on its own, PostgreSQL for
// replicas of which one is active. Bodies are JSON that the engine makes; an implementation stores
// them and does not read them.
package state

import (
	"errors"
	"time"
)

// The documents Read and Write know.
const (
	DocumentVault       = "vault"
	DocumentFleet       = "fleet"
	DocumentPreferences = "preferences"
)

// Store is the state of a serve. The implementation reads it once and writes through, what is stored
// first and its own copy second. Missing things are fs.ErrNotExist. A write by a process that is not
// active any more is ErrNotActive, except where a method says otherwise.
type Store interface {
	// Active reports whether this process may act for the installation now. It is asked right before
	// every call to a provider.
	Active() bool
	// Read returns the document.
	Read(name string) ([]byte, error)
	// Write replaces the document.
	Write(name string, body []byte) error

	// Login returns the login of the account.
	Login(key string) (Login, error)
	// FileLogin stores a login a person has signed in to. The one already held changes nothing, and is
	// ErrRejected or ErrAttemptOpen while it is in that state. A login whose refresh token was used
	// before is ErrSpent, one another account holds is a *HeldError. An empty refreshToken says the
	// login has none: any number of accounts may hold such a login, and Refresh answers ErrRejected
	// for it without calling send.
	FileLogin(key string, body []byte, refreshToken string) error
	// RemoveLogin removes the account's login; no login is not an error.
	RemoveLogin(key string) error
	// Refresh is the only way to a new pair. send gets the login to renew and answers the next one and
	// its refresh token, "" when the provider sent none and the old one stays valid. A send that fails
	// is judged by Judge; wrap ErrRefused or a *CallError. A new pair is kept even when the process
	// stops being active while send runs. Refresh does not call send and answers ErrRejected,
	// ErrAttemptOpen, ErrWaiting, ErrChanged or ErrNotActive.
	Refresh(key string, send func(body []byte) (next []byte, refreshToken string, err error)) error

	// Runs returns every run by id, the meter's document (nil while there is none) and the requests
	// that earlier active processes sent and nobody has taken in yet.
	Runs() (runs map[string][]byte, meter []byte, earlier []Request, err error)
	// SaveRuns stores, in one step, the changed runs, removes the gone ones, replaces the meter's
	// document and removes the requests with the ended ids.
	SaveRuns(changed map[string][]byte, gone []string, meter []byte, ended []string) error
	// Dispatch writes a request down before it is sent to a provider, with its run: run is stored as
	// it is when the store has none by the id; of a stored one only "account" changes, to the
	// request's AccountKey. Unless it answers
	// nil the request must not be sent; ErrNotActive says this process may not send at all. For a
	// request that moves to another account it is called again with the same id.
	Dispatch(request Request, run []byte) error
	// Finish records what an ended request used, by a process that is not active any more. A request
	// that is gone takes nothing and is not an error.
	Finish(requestID string, result []byte) error
}

// Login is an account's login: the oauth object of a Claude account, the text of auth.json of a
// Codex one.
type Login struct {
	Body []byte
	// Generation changes with every new pair and every sign-in and is never used twice.
	Generation int64
	// Rejected: the provider refused this generation, a person has to sign in.
	Rejected bool
	// Open: a refresh of it is under way that is not this process's.
	Open bool
}

// Request is one request on its way to a provider.
type Request struct {
	ID         string
	RunID      string
	UserID     string
	AccountKey string
	// StartedAt and Result are set by what Runs returns. Result is nil while the request is open.
	StartedAt time.Time
	Result    []byte
}

var (
	// ErrNotActive: another process is, or may be, the active one.
	ErrNotActive = errors.New("this process is not the active one")
	// ErrRefused: the provider refused the login (send's answer to 400, 401 and 403).
	ErrRefused = errors.New("the provider refused the login")
	// ErrRejected: the login was refused before, a person has to sign in.
	ErrRejected = errors.New("the login was refused, sign in again")
	// ErrAttemptOpen: a refresh of the login is open, and only its holder may end it.
	ErrAttemptOpen = errors.New("a refresh of the login is open")
	// ErrWaiting: the login may not be sent again yet.
	ErrWaiting = errors.New("the login waits before its next refresh")
	// ErrChanged: the stored login is not the one this process holds; read it again.
	ErrChanged = errors.New("the login has changed")
	// ErrSpent: the refresh token was used before.
	ErrSpent = errors.New("this login was used already, sign in again")
)

// HeldError: the refresh token is another account's.
type HeldError struct{ AccountKey string }

func (e *HeldError) Error() string { return "this login is the one of " + e.AccountKey }

// CallError is why a call at a token endpoint brought no pair, other than a refusal.
type CallError struct {
	Err error
	// Unused: the provider is known not to have used the login (no connection was made, or 429).
	Unused bool
	// Wait is how long to leave the login alone.
	Wait time.Duration
}

func (e *CallError) Error() string { return e.Err.Error() }

// Unwrap gives the cause.
func (e *CallError) Unwrap() error { return e.Err }

// UnknownWait is the least time between a call whose outcome is unknown and the next one.
const UnknownWait = time.Minute

// Judge says what becomes of a login after send failed: rejected, or left alone for wait. Only a
// *CallError that is Unused may wait less than UnknownWait.
func Judge(err error) (rejected bool, wait time.Duration) {
	if errors.Is(err, ErrRefused) {
		return true, 0
	}
	var call *CallError
	if !errors.As(err, &call) {
		return false, UnknownWait
	}
	if call.Unused {
		return false, call.Wait
	}
	return false, max(call.Wait, UnknownWait)
}
