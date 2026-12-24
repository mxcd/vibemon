package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/mxcd/vibemon/internal/state"
)

// documentMeter is what a store keeps the meter's document under, beside the ones state names.
const documentMeter = "meter"

// The kinds of what is stored.
const (
	storedDocument = "document"
	storedLogin    = "login"
	storedRun      = "run"
)

// unparsed is one thing stored that does not parse. Its cause may quote the content.
type unparsed struct {
	kind, name string
	cause      error
}

func (e *unparsed) Error() string {
	what := "the " + e.kind + " " + e.name
	if e.kind == storedLogin {
		what = "the login of " + e.name
	}
	return fmt.Sprintf("%s does not parse: %v", what, e.cause)
}

func (e *unparsed) Unwrap() error { return e.cause }

// wrongField names the field a value of the wrong type sits in, and says nothing where the cause
// does not: its words may quote the content.
func wrongField(err error) string {
	var wrong *json.UnmarshalTypeError
	if errors.As(err, &wrong) && wrong.Field != "" {
		return " (the field " + wrong.Field + " has the wrong type)"
	}
	return ""
}

// parseStored reads everything that is stored into the types the engine works with: the documents,
// the meter's among them, the logins by account key and the runs by id. What an election accepts and
// what an import takes is decided here alone.
func parseStored(documents, logins, runs map[string][]byte) error {
	read := func(kind, name string, body []byte, into any) error {
		if err := json.Unmarshal(body, into); err != nil {
			return &unparsed{kind, name, err}
		}
		return nil
	}
	shapes := map[string]func() any{
		state.DocumentVault:       func() any { return &Vault{} },
		state.DocumentFleet:       func() any { return &fleetState{} },
		state.DocumentPreferences: func() any { return &prefs{} },
		documentMeter:             func() any { return &runsFile{} },
	}
	for name, body := range documents {
		shape, known := shapes[name]
		if !known || name == state.DocumentVault && len(bytes.TrimSpace(body)) == 0 {
			continue
		}
		if err := read(storedDocument, name, body, shape()); err != nil {
			return err
		}
	}
	for key, body := range logins {
		into := any(&OAuth{})
		if keyKind(key) == kindCodex {
			into = &codexAuth{}
		}
		if err := read(storedLogin, key, body, into); err != nil {
			return err
		}
	}
	for id, body := range runs {
		if err := read(storedRun, id, body, &run{}); err != nil {
			return err
		}
	}
	return nil
}
