package replica

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// Ready answers whether this replica takes requests: the active one once it has loaded the state; a
// standby that read the row within the last 3 s with somebody active, or gone less than a minute, and
// that has opened the whole stored state with its own keys and parsed it within the last minute.
func (r *Replica) Ready(context.Context) error {
	if r.ended.Load() {
		return errors.New("replica: ending")
	}
	if r.serving.Load() {
		if !r.options.Store.Active() {
			return errors.New("replica: not the active one any more")
		}
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case time.Since(r.readAt) > readWithin:
		return errors.New("replica: the database does not answer")
	case r.gone >= goneWithin:
		return errors.New("replica: nobody is active")
	case time.Since(r.inspectedAt) > inspectWithin:
		return errors.New("replica: the stored state was not opened and parsed")
	}
	return nil
}

// WriteMetrics writes the replica's metrics in the text format.
func (r *Replica) WriteMetrics(w io.Writer) error {
	active := 0
	if r.serving.Load() && r.options.Store.Active() {
		active = 1
	}
	unstored := r.options.Store.Unsettled().Pairs
	r.mu.Lock()
	epoch, retirable, attempt, held, passed := r.epoch, 0, r.oldestAttempt, r.held, r.passed
	if r.retirable {
		retirable = 1
	}
	r.mu.Unlock()
	_, err := fmt.Fprintf(w, "# TYPE vibemon_active gauge\nvibemon_active %d\n"+
		"# TYPE vibemon_active_changes_total counter\nvibemon_active_changes_total %d\n"+
		"# TYPE vibemon_login_unstored gauge\nvibemon_login_unstored %d\n"+
		"# TYPE vibemon_forward_wait_seconds summary\nvibemon_forward_wait_seconds_sum %g\nvibemon_forward_wait_seconds_count %d\n",
		active, epoch, unstored, held.Seconds(), passed)
	if err != nil || active == 0 {
		return err
	}
	// What only the active one looks at.
	_, err = fmt.Fprintf(w, "# TYPE vibemon_attempt_open_seconds gauge\nvibemon_attempt_open_seconds %g\n"+
		"# TYPE vibemon_seal_key_retirable gauge\nvibemon_seal_key_retirable %d\n", attempt.Seconds(), retirable)
	return err
}
