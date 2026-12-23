package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"slices"
	"time"
)

// Spreading the weekly windows of vibemon serve's ChatGPT accounts across the week (MaPa,
// 10.12.2026; hack/sim/reset_stagger.py is the simulation behind it).
//
// A ChatGPT account's weekly window starts with the first request after the last one ran out and
// resets seven days later. Accounts that become fresh together (OpenAI reset every account on
// 03.12.2026, or one busy morning uses them all) reset together from then on, and a pool whose
// resets fall together is dry for days once it is spent and loses a quiet stretch's allowance in one
// reset. So serve gives every window that ran out a start (planStart), apart from the other
// accounts' resets, and sends a test prompt at that start (startWindow), which is what makes the
// window run. Until its start the account is held: it answers only when no other account can
// (rank, pickFor), so no request is ever refused for the spread, and a request it does answer starts
// its window early. A window whose reset already lies apart from the others starts the minute it ran
// out, so no allowance waits unused for the first request.
//
// A Claude account's week resets at a fixed slot whatever is sent (Anthropic's help centre, and the
// history of 12.11. to 10.12.2026), so there is nothing to place: only ChatGPT logins are spread.
//
// Unverified against real traffic, treat as such: that the test prompt starts the window (seen for
// real requests: an account at 0 % showed a fixed reset once it had answered one), and how the
// spread behaves over weeks.

const (
	// spreadInterval is how often serve plans the windows and sends the prompts that are due.
	spreadInterval = time.Minute
	// windowIdleSlack: wham/usage reports an account without a running window as resetting a whole
	// window from the moment it was asked, a running one sooner by however long it has run. A window
	// younger than this reads as none; the next poll, three minutes on, tells them apart.
	windowIdleSlack = time.Minute
	// spreadFresh is how old an account's numbers may be to say that no window runs on it.
	spreadFresh = 4 * activePollInterval
	// holdWorth: holding a window back four hours is worth it for one hour more between its reset and
	// the nearest other one. Judgement, not measured: it keeps a window from waiting days for a
	// placing that is barely better.
	holdWorth = 4
	// promptRetry is the least time between two test prompts to one account: when the first one did
	// not make the window run, the next poll would otherwise have it sent again every minute.
	promptRetry = time.Hour
	promptWait  = 2 * time.Minute
)

// windowSeat is one ChatGPT login in the spread.
type windowSeat struct {
	key string
	// idle: no weekly window runs, the next request starts one. reset is the running window's.
	idle  bool
	reset time.Time
}

// weeklyIdle reports whether no weekly window runs on the account u was polled from.
func weeklyIdle(u *Usage) bool {
	g := u.Weekly
	if g.WindowSeconds < weekSeconds || g.ResetsAt == nil || g.Percent > 0 {
		return false
	}
	return g.ResetsAt.Sub(u.FetchedAt) >= time.Duration(g.WindowSeconds)*time.Second-windowIdleSlack
}

// windowSeats are the accounts the spread places: every ChatGPT login serve can send with whose
// numbers say where its weekly window stands. An account whose numbers are too old to say whether a
// window runs is left out until its next poll.
func windowSeats(v Vault, st *fleetState, now time.Time) []windowSeat {
	var seats []windowSeat
	for _, key := range keysOfKind(v, kindCodex) {
		a := v[key]
		u, polled := st.Usage[key]
		if a.APIKey != "" || a.unsendable() != "" || !polled || u.Weekly.WindowSeconds < weekSeconds || u.Weekly.ResetsAt == nil {
			continue
		}
		switch {
		case weeklyIdle(&u) && now.Sub(u.FetchedAt) <= spreadFresh:
			seats = append(seats, windowSeat{key: key, idle: true})
		case !weeklyIdle(&u) && u.Weekly.ResetsAt.After(now):
			seats = append(seats, windowSeat{key: key, reset: *u.Weekly.ResetsAt})
		}
	}
	return seats
}

// planStart is when a window that could start now should: as early as it lies apart from others, the
// resets of the running windows and the starts planned before it, by a week's share per seat. When
// nothing within reach is that far apart, the start that is worth its wait (holdWorth) is taken. A
// window is never held longer than a week less that share, which is what the last of seats windows
// that ran out together waits.
func planStart(now time.Time, others []time.Time, seats int) time.Time {
	if len(others) == 0 || seats < 2 {
		return now
	}
	ideal := weekLength / time.Duration(seats)
	// around is d as a point of the week, from now on.
	around := func(d time.Duration) time.Duration { return (d%weekLength + weekLength) % weekLength }
	// apart is how far a start after hold lies from the nearest of others, around the week; more than
	// ideal counts as ideal.
	apart := func(hold time.Duration) time.Duration {
		least := ideal
		for _, o := range others {
			d := around(o.Sub(now) - hold)
			least = min(least, d, weekLength-d)
		}
		return least
	}
	// The best start is where the distance peaks: at once, at the longest hold, where it reaches
	// ideal on either side of another reset, or half way between two of them.
	holds := []time.Duration{0, weekLength - ideal}
	for i, o := range others {
		at := around(o.Sub(now))
		holds = append(holds, around(at+ideal), around(at-ideal))
		for _, p := range others[i+1:] {
			middle := (at + around(p.Sub(now))) / 2
			holds = append(holds, middle, around(middle+weekLength/2))
		}
	}
	slices.Sort(holds)
	best, worth := time.Duration(0), apart(0)
	for _, hold := range holds {
		if w := apart(hold) - hold/holdWorth; hold <= weekLength-ideal && w > worth {
			best, worth = hold, w
		}
	}
	return now.Add(best)
}

// planWindows gives every idle seat its start. A start planned earlier is kept, so a window's start
// does not move with every look at it; a new one is placed among the running windows and the starts
// already planned, in the order of the keys.
func planWindows(seats []windowSeat, planned map[string]time.Time, now time.Time) map[string]time.Time {
	plan := map[string]time.Time{}
	var others []time.Time
	var unplanned []string
	for _, seat := range seats {
		start, kept := planned[seat.key]
		switch {
		case !seat.idle:
			others = append(others, seat.reset)
		case kept:
			plan[seat.key] = start
			others = append(others, laterOf(start, now)) // a start that is due happens now
		default:
			unplanned = append(unplanned, seat.key)
		}
	}
	slices.Sort(unplanned)
	for _, key := range unplanned {
		plan[key] = planStart(now, others, len(seats))
		others = append(others, plan[key])
	}
	return plan
}

func laterOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// windowHeld: no weekly window runs on the account and its next one is planned to start later, so
// the account answers only when no other can.
func (st *fleetState) windowHeld(key string, u *Usage, now time.Time) bool {
	start, planned := st.WindowStart[key]
	return planned && start.After(now) && u != nil && weeklyIdle(u)
}

// spreadLoop plans the windows and sends the prompts that are due, every spreadInterval until ctx
// ends. With spreadWindows off it drops the starts an earlier run planned, which would otherwise
// hold their accounts for good, and returns.
func (s *server) spreadLoop(ctx context.Context) {
	if !s.cfg.SpreadWindows {
		if len(readFleet().WindowStart) > 0 {
			_, _ = updateFleet(func(st *fleetState) { st.WindowStart = nil })
		}
		return
	}
	tick := time.NewTicker(spreadInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.spreadWindows(ctx)
		}
	}
}

// spreadWindows plans a start for every ChatGPT login without a running window, notes the plan in
// fleet.json, where the ranking reads which accounts are held, and sends the test prompt of every
// start that is due.
func (s *server) spreadWindows(ctx context.Context) {
	v, err := loadVault()
	if err != nil {
		return // the poll reports a vault that does not read
	}
	now := s.now()
	st, err := loadFleet()
	if err != nil {
		log.Printf("vibemon serve: the ledger did not read, no window is planned: %v", err)
		return
	}
	plan := planWindows(windowSeats(v, &st, now), st.WindowStart, now)
	if !maps.EqualFunc(plan, st.WindowStart, time.Time.Equal) {
		for key, start := range plan {
			if _, planned := st.WindowStart[key]; !planned && start.After(now) {
				log.Printf("vibemon serve: %s: its weekly window ran out; held until %s, apart from the other accounts' resets, unless no other account can answer",
					v[key].Email, start.Format("02.01.2006 15:04 MST"))
			}
		}
		if _, err := updateFleet(func(st *fleetState) { st.WindowStart = plan }); err != nil {
			log.Printf("vibemon serve: the planned window starts were not written: %v", err)
			return // nothing is prompted on a plan the ranking cannot read
		}
		s.dropRankings()
	}
	for _, key := range slices.Sorted(maps.Keys(plan)) {
		if plan[key].After(now) || ctx.Err() != nil {
			continue
		}
		due, err := notePrompt(key, now)
		if err != nil {
			log.Printf("vibemon serve: the test prompt's time was not written, none is sent: %v", err)
			return
		}
		if !due {
			continue
		}
		a := v[key]
		outcome := "ok"
		if err := s.startWindow(ctx, a); err != nil {
			outcome = "failed"
			log.Printf("vibemon serve: %s: the test prompt that starts its weekly window failed, next try in %s: %v", a.Email, promptRetry, err)
		} else {
			log.Printf("vibemon serve: %s: test prompt sent, its weekly window starts now", a.Email)
		}
		s.metrics.inc("vibemon_window_prompts_total", "harness", kindCodex, "account", a.Email, "outcome", outcome)
	}
}

// notePrompt writes down that the account's test prompt goes out now; false when one went out less
// than promptRetry ago.
func notePrompt(key string, now time.Time) (due bool, err error) {
	_, err = updateFleet(func(st *fleetState) {
		if due = now.Sub(st.Prompted[key]) >= promptRetry; !due {
			return
		}
		maps.DeleteFunc(st.Prompted, func(_ string, at time.Time) bool { return now.Sub(at) >= promptRetry })
		if st.Prompted == nil {
			st.Prompted = map[string]time.Time{}
		}
		st.Prompted[key] = now
	})
	return due, err
}

// windowPrompt is the request that starts a window: the least a ChatGPT login's Responses endpoint
// answers (checked against chatgpt.com on 10.12.2026: 200, 18 tokens in, 5 out), as codex shapes a
// turn (a stream, nothing stored), with one word to answer.
func windowPrompt(model string) []byte {
	raw, _ := json.Marshal(map[string]any{
		"model":        model,
		"instructions": "Answer with the single word ok.",
		"input": []any{map[string]any{"type": "message", "role": "user",
			"content": []any{map[string]string{"type": "input_text", "text": "ok"}}}},
		"tools": []any{}, "tool_choice": "auto", "parallel_tool_calls": false,
		"reasoning": map[string]string{"effort": "low"},
		"store":     false, "stream": true,
	})
	return raw
}

// codexModelsVersion is the client_version the model list is asked with: the codex its shape was
// read from.
const codexModelsVersion = "0.169.0"

// startWindow sends a's test prompt and reads the answer to its end. It never refreshes a login: a
// token about to expire waits for the poll, which refreshes it under vault.lock within minutes, so
// the spread adds no refresher (the rule of refreshCodexAuth).
func (s *server) startWindow(ctx context.Context, a *Account) error {
	auth, err := readCodexAuth(codexHome(a.Email))
	if err != nil {
		return err
	}
	// After the credential: the schedule was planned from a vault read that may be minutes old.
	if err := mustBeFiled(a); err != nil {
		return err
	}
	if codexTokenStale(auth.Tokens.AccessToken, s.now()) {
		return fmt.Errorf("its token is about to expire: after the next poll's refresh")
	}
	ctx, cancel := context.WithTimeout(ctx, promptWait)
	defer cancel()
	// ask sends one request as a and answers the body of a 2xx.
	ask := func(method, path string, body []byte) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, method, s.upstream(kindCodex, a).String()+path, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+auth.Tokens.AccessToken)
		req.Header.Set("ChatGPT-Account-Id", auth.Tokens.AccountID)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "text/event-stream")
		}
		req.Header.Set("Originator", "vibemon")
		req.Header.Set("User-Agent", "vibemon/"+version)
		resp, err := s.send(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		answer, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if resp.StatusCode/100 != 2 {
			return nil, fmt.Errorf("%s %s: upstream answered %s", method, path, statusAndCode(resp.StatusCode, answer))
		}
		return answer, err
	}
	model := s.cfg.SpreadModel
	if model == "" {
		// The model names change with every release of codex: the first one upstream lists for the
		// account is one it answers.
		raw, err := ask(http.MethodGet, "/backend-api/codex/models?client_version="+codexModelsVersion, nil)
		if err != nil {
			return err
		}
		var list struct {
			Models []struct {
				Slug string `json:"slug"`
			} `json:"models"`
		}
		if err := json.Unmarshal(raw, &list); err != nil || len(list.Models) == 0 || list.Models[0].Slug == "" {
			return fmt.Errorf("upstream's model list names no model (set spreadModel in server.json)")
		}
		model = list.Models[0].Slug
	}
	_, err = ask(http.MethodPost, "/backend-api/codex/responses", windowPrompt(model))
	return err
}
