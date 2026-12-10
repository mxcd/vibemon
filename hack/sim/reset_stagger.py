#!/usr/bin/env python3
"""Does it pay to spread the weekly resets of a pool of accounts across the week?

A pool of accounts, each with a weekly allowance, serves an hourly demand. Two window models:

  fixed     the window resets at a fixed weekly slot per account, whatever was used (Claude:
            help centre, and vibemon's own history, 12.11. to 10.12.2026)
  anchored  the window starts with the first request after the last one ran out and resets seven
            days later (Codex: wham/usage reports now + 7 d for an account at 0 %)

Demand that finds every account empty is lost (the person or the agent waits). Each cell reads

  served %   share of the demand served
  dry h      hours a week the pool had nothing to give
  longest h  the longest such stretch of a week, 95th percentile of the weeks

Standard library only:  python3 hack/sim/reset_stagger.py [--weeks 400] [--seed 1]
"""

import argparse
import random

WEEK = 168
SWITCH_MARGIN = 1.25  # vibemon's switchMargin: new work spreads over accounts this close to the first
EMPTY = 1e-9
LOADS = [0.6, 0.9, 1.2, 2.0]


# ---- demand -------------------------------------------------------------------------------------

def shape_gradual(rng, weeks):
    """Office weeks: weekdays 9 to 19 full, evenings 40 %, weekend days 30 %, 20 % noise."""
    out = []
    for h in range(weeks * WEEK):
        day, hour = (h // 24) % 7, h % 24
        if day < 5:
            base = 1.0 if 9 <= hour < 19 else 0.4 if 19 <= hour < 24 else 0.0
        else:
            base = 0.3 if 10 <= hour < 20 else 0.0
        out.append(base * rng.uniform(0.8, 1.2))
    return out


def shape_flat(rng, weeks):
    """Agents around the clock."""
    return [rng.uniform(0.8, 1.2) for _ in range(weeks * WEEK)]


def shape_peaky(rng, weeks):
    """30 % of a week as office work, 70 % in two bursts of 6 to 18 hours at random times."""
    base = shape_gradual(rng, weeks)
    out = []
    for w in range(weeks):
        week = base[w * WEEK:(w + 1) * WEEK]
        total = sum(week)
        week = [v * 0.3 for v in week]
        for _ in range(2):
            start, length = rng.randrange(WEEK), rng.randint(6, 18)
            for h in range(start, min(start + length, WEEK)):
                week[h] += 0.35 * total / length
        out.extend(week)
    return out


def shape_crunch(rng, weeks):
    """Peaky, in quiet and crunch stretches: every 2 to 6 days the level changes, 0.3 to 2.2 times
    the mean, at any hour of the week."""
    out = shape_peaky(rng, weeks)
    h = 0
    while h < len(out):
        factor, until = rng.choice([0.3, 0.6, 1.0, 1.4, 2.2]), h + rng.randint(48, 144)
        for i in range(h, min(until, len(out))):
            out[i] *= factor
        h = until
    return out


SHAPES = {"gradual": shape_gradual, "flat 24/7": shape_flat, "peaky": shape_peaky, "quiet and crunch": shape_crunch}


def demand(shape, load, capacity, weeks, seed):
    """An hourly demand whose mean week is load times the pool's weekly capacity."""
    series = SHAPES[shape](random.Random(seed), weeks)
    scale = load * capacity * weeks / sum(series)
    return [v * scale for v in series]


# ---- the pool -----------------------------------------------------------------------------------

class Account:
    def __init__(self, cap, slot=0.0):
        self.cap, self.slot = cap, slot
        self.used = 0.0
        self.end = None    # anchored: when the running window ends; None while none runs
        self.hold = None   # anchored: the hour its window is planned to start; None once it has
        self.strict = False  # a held account serves nothing before its slot, whoever waits

    def left(self):
        return self.cap - self.used

    def usable(self, t):
        return self.left() > EMPTY and not (self.strict and self.hold is not None and t < self.hold)

    def time_left(self, t, model):
        if model == "fixed":
            return WEEK - (t - self.slot) % WEEK
        return WEEK if self.end is None else self.end - t

    def pace(self, t, model):
        """vibemon's pace: the share of the budget left over the share of the window left."""
        return (self.left() / self.cap) / max(self.time_left(t, model) / WEEK, 1 / 500)


def by_pace(accounts, t, model):
    """vibemon today: the furthest behind its schedule first, new work spread over the accounts
    within the margin of it (sessions.go, assignSession). An account held for its slot is the last
    resort."""
    free = sorted((a for a in accounts if a.hold is None), key=lambda a: -a.pace(t, model))
    held = [[a] for a in sorted((a for a in accounts if a.hold is not None), key=lambda a: a.hold)]
    if not free:
        return held
    top = free[0].pace(t, model)
    head = [a for a in free if a.pace(t, model) * SWITCH_MARGIN >= top]
    return [head] + [[a] for a in free[len(head):]] + held


def by_reset(accounts, t, model):
    """One account after the other: the window that closes next, a new window only when the
    running ones are empty."""
    return [[a] for a in sorted(accounts, key=lambda a: (a.end is None and model == "anchored", a.time_left(t, model)))]


def simulate(accounts, series, model, order, ping=None):
    """Runs the pool over the demand. ping, for the anchored model: 'expiry' sends a test prompt
    the hour a window ran out, so the next one runs at once; 'spread' does the same and first
    moves the windows to evenly spread slots, 'spread strict' without serving from an account
    before its slot."""
    weeks = len(series) // WEEK
    served = 0.0
    dry, longest, stretch = [0] * weeks, [0] * weeks, 0
    if ping in ("spread", "spread strict"):
        for i, a in enumerate(accounts):
            a.hold, a.strict = i * WEEK / len(accounts), ping == "spread strict"
    for t, want in enumerate(series):
        for a in accounts:
            if model == "fixed":
                if t >= 1 and (t - a.slot) % WEEK < 1:
                    a.used = 0.0
            elif a.end is not None and t >= a.end:
                a.used, a.end = 0.0, None
            if model == "anchored" and a.end is None and ping and (a.hold is None or t >= a.hold):
                a.end, a.hold = t + WEEK, None  # the test prompt: a window runs from now
        got = 0.0
        for group in order([a for a in accounts if a.usable(t)], t, model) if any(a.usable(t) for a in accounts) else []:
            while group and want - got > EMPTY:
                share = (want - got) / len(group)
                for a in group:
                    take = min(share, a.left())
                    if model == "anchored" and a.end is None:
                        a.end, a.hold = t + WEEK, None  # real work starts the window, planned or not
                    a.used += take
                    got += take
                group = [a for a in group if a.left() > EMPTY]
        served += got
        week = t // WEEK
        if want - got > 1e-6 * max(want, 1) or not any(a.usable(t) for a in accounts):
            dry[week] += 1
            stretch += 1
            longest[week] = max(longest[week], stretch)
        else:
            stretch = 0
    warm = 4  # weeks left out: the start, and the one-off cost of moving the windows apart
    return (100 * served / sum(series), sum(dry[warm:]) / (weeks - warm),
            sorted(longest[warm:])[int(0.95 * (weeks - warm - 1))])


# ---- the scenarios ------------------------------------------------------------------------------

def fixed_layouts():
    even5 = [20] * 5
    mapa = [20, 20, 20, 20, 10]  # four Ultra and the Team seat, about half an Ultra by metered cost
    return {
        "5 equal, same hour": (even5, [0, 0, 0, 0, 0]),
        "5 equal, within one day": (even5, [0, 3, 6, 9, 12]),
        "5 equal, evenly spread": (even5, [i * WEEK / 5 for i in range(5)]),
        "MaPa's pool, same hour": (mapa, [0, 0, 0, 0, 0]),
        # 10.12.2026, hours from Monday 00:00: Sat 03, Sat 16, Sun 08, Tue 16 (Ultra), Thu 05 (Team)
        "MaPa's pool, real slots": (mapa, [123, 136, 152, 40, 77]),
        "MaPa's pool, evenly spread": (mapa, [i * WEEK / 5 for i in range(5)]),
    }


ANCHORED = {
    "today: by pace, no test prompt": (by_pace, None),
    "one account after the other": (by_reset, None),
    "prompt when a window runs out": (by_pace, "expiry"),
    "  and spread, held as last resort": (by_pace, "spread"),
    "  and spread, held strictly": (by_pace, "spread strict"),
}


def table(title, rows):
    """rows: name to a function of the load that answers (served, dry, longest)."""
    print(title)
    print(f"  {'demand, in pool weeks':<34}" + "".join(f"{f'{load:.1f} x':>24}" for load in LOADS))
    print(f"  {'':<34}" + f"{'served   dry  longest':>24}" * len(LOADS))
    for name, run in rows.items():
        cells = "".join("{:>10.1f} %{:>5.0f} h{:>5.0f} h".format(*run(load)) for load in LOADS)
        print(f"  {name:<34}{cells}")
    print()


def main():
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--weeks", type=int, default=400)
    p.add_argument("--seed", type=int, default=1)
    args = p.parse_args()

    print("# Fixed weekly slots (Claude): does the layout of the resets matter?\n")
    for shape in SHAPES:
        rows = {}
        for name, (caps, slots) in fixed_layouts().items():
            def run(load, caps=caps, slots=slots):
                series = demand(shape, load, sum(caps), args.weeks, args.seed)
                return simulate([Account(c, s) for c, s in zip(caps, slots)], series, "fixed", by_pace)
            rows[name] = run
        table(shape, rows)

    print("# Windows that start with the first request (Codex): what a test prompt buys\n")
    for n in (3, 5):
        for shape in SHAPES:
            rows = {}
            for name, (order, ping) in ANCHORED.items():
                def run(load, order=order, ping=ping):
                    series = demand(shape, load, 100, args.weeks, args.seed)
                    return simulate([Account(100 / n) for _ in range(n)], series, "anchored", order, ping)
                rows[name] = run
            table(f"{n} equal accounts, {shape}", rows)


if __name__ == "__main__":
    main()
