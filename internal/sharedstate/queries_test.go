package sharedstate_test

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mxcd/vibemon/internal/sharedstate/internal/sqlc"
	"github.com/mxcd/vibemon/internal/testdatabase"
)

func TestMain(m *testing.M) { os.Exit(testdatabase.Main(m).Run()) }

func queries(t *testing.T) *sqlc.Queries {
	t.Helper()
	return sqlc.New(testdatabase.Postgres(t).PostgresPool())
}

func must[T any](t *testing.T) func(T, error) T {
	return func(value T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

func TestOnlyTheActiveOneWrites(t *testing.T) {
	ctx, q := context.Background(), queries(t)
	if row := must[sqlc.ReadLeadershipRow](t)(q.ReadLeadership(ctx)); row.Phase != "new" || row.GoneSeconds < 1e6 {
		t.Fatalf("before anybody was active: %+v", row)
	}
	first := must[sqlc.BecomeActiveRow](t)(q.BecomeActive(ctx, sqlc.BecomeActiveParams{Holder: "a", Address: "x", Secret: "s"}))
	if _, err := q.BecomeActive(ctx, sqlc.BecomeActiveParams{Holder: "b"}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a second one while the first is active: %v", err)
	}
	if row := must[sqlc.ReadLeadershipRow](t)(q.ReadLeadership(ctx)); row.Holder != "a" || row.Secret != "s" || row.GoneSeconds >= 0 {
		t.Fatalf("while one is active: %+v", row)
	}
	dispatch := func(epoch int64, id, account string) int64 {
		t.Helper()
		return must[int64](t)(q.Dispatch(ctx, sqlc.DispatchParams{Epoch: epoch, ID: id, RunID: "run", UserID: "u", AccountKey: account, Run: `{"account":"` + account + `","unmetered":1}`}))
	}
	if n := dispatch(first.Epoch, "r1", "one"); n != 1 {
		t.Fatalf("dispatch of the active one: %d", n)
	}
	dispatch(first.Epoch, "r1", "two")
	if runs := must[[]sqlc.Run](t)(q.ListRuns(ctx)); len(runs) != 1 || runs[0].Body != `{"account": "two", "unmetered": 1}` {
		t.Fatalf("runs after a move: %+v", runs)
	}
	if n := must[int64](t)(q.HandOver(ctx, first.Epoch)); n != 1 {
		t.Fatal("hand over")
	}
	if n := dispatch(first.Epoch, "r2", "three"); n != 0 {
		t.Fatalf("dispatch after the hand-over: %d", n)
	}
	if _, err := q.StayActive(ctx, first.Epoch); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("renewing after the hand-over: %v", err)
	}
	if _, err := q.StillActive(ctx, first.Epoch); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("still active after the hand-over: %v", err)
	}
	second := must[sqlc.BecomeActiveRow](t)(q.BecomeActive(ctx, sqlc.BecomeActiveParams{Holder: "b"}))
	earlier := must[[]sqlc.Request](t)(q.ListEarlierRequests(ctx, second.Epoch))
	if len(earlier) != 1 || earlier[0].ID != "r1" || earlier[0].AccountKey != "two" {
		t.Fatalf("earlier requests: %+v", earlier)
	}
	if n := must[int64](t)(q.FinishRequest(ctx, sqlc.FinishRequestParams{ID: "r1", Result: "done"})); n != 1 {
		t.Fatal("finish")
	}
	if n := must[int64](t)(q.FinishRequest(ctx, sqlc.FinishRequestParams{ID: "r1", Result: "again"})); n != 0 {
		t.Fatal("a second result")
	}
}

func TestAttemptsAndSpentLogins(t *testing.T) {
	ctx, q := context.Background(), queries(t)
	put := func(key, digest string) int64 {
		t.Helper()
		if err := q.PutLogin(ctx, sqlc.PutLoginParams{AccountKey: key, Login: "v1.sealed", Digest: pgtype.Text{String: digest, Valid: true}}); err != nil {
			t.Fatal(err)
		}
		return must[sqlc.Login](t)(q.GetLogin(ctx, key)).Generation
	}
	spent := func(digest string) bool { t.Helper(); return must[bool](t)(q.IsSpent(ctx, digest)) }
	begin := func(key string, generation int64) error {
		_, err := q.BeginAttempt(ctx, sqlc.BeginAttemptParams{AccountKey: key, Generation: generation, Attempt: "try", Holder: "a"})
		return err
	}

	generation := put("acc", "d1")
	if err := begin("acc", generation); err != nil {
		t.Fatal(err)
	}
	if err := begin("acc", generation); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a second attempt: %v", err)
	}
	store := func(digest string, generation int64) int64 {
		t.Helper()
		return must[int64](t)(q.StoreLogin(ctx, sqlc.StoreLoginParams{AccountKey: "acc", Generation: generation, Attempt: "try", Login: "v1.next", Digest: digest}))
	}
	// no new refresh token: the old one is not spent
	if store("d1", generation) != 1 || spent("d1") {
		t.Fatal("a pair with the same refresh token")
	}
	next := must[sqlc.Login](t)(q.GetLogin(ctx, "acc")).Generation
	if next == generation || store("d2", generation) != 0 {
		t.Fatal("an older attempt stored over a newer pair")
	}
	if err := begin("acc", next); err != nil {
		t.Fatal(err)
	}
	if store("d2", next) != 1 || !spent("d1") || spent("d2") {
		t.Fatal("a new refresh token spends the old one")
	}

	generation = must[sqlc.Login](t)(q.GetLogin(ctx, "acc")).Generation
	if err := begin("acc", generation); err != nil {
		t.Fatal(err)
	}
	if n := must[int64](t)(q.CloseAttempt(ctx, sqlc.CloseAttemptParams{AccountKey: "acc", Generation: generation, Attempt: "try", WaitSeconds: 60})); n != 1 {
		t.Fatal("close")
	}
	if err := begin("acc", generation); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("an attempt while waiting: %v", err)
	}
	// removed while waiting: spent. Removed at rest: not.
	must[int64](t)(q.RemoveLogin(ctx, "acc"))
	put("quiet", "d3")
	must[int64](t)(q.RemoveLogin(ctx, "quiet"))
	if !spent("d2") || spent("d3") {
		t.Fatal("removal")
	}

	generation = put("acc", "d4")
	if err := begin("acc", generation); err != nil {
		t.Fatal(err)
	}
	must[int64](t)(q.RejectLogin(ctx, sqlc.RejectLoginParams{AccountKey: "acc", Generation: generation, Attempt: "try"}))
	if err := begin("acc", generation); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("an attempt with a refused login: %v", err)
	}
}
