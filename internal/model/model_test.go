package model

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func TestNormalizeScopes(t *testing.T) {
	cases := []struct {
		name    string
		in      []Scope
		want    []Scope
		invalid bool
	}{
		{"fixed order", []Scope{ScopeInference, ScopeRead}, []Scope{ScopeRead, ScopeInference}, false},
		{"duplicates dropped", []Scope{ScopeWrite, ScopeWrite}, []Scope{ScopeWrite}, false},
		{"none", nil, nil, true},
		{"unknown", []Scope{ScopeRead, "admin"}, nil, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := NormalizeScopes(c.in)
			if c.invalid {
				if !errors.Is(err, ErrInvalid) {
					t.Fatalf("err = %v, want ErrInvalid", err)
				}
				return
			}
			if err != nil || !slices.Equal(got, c.want) {
				t.Fatalf("got %v, %v; want %v", got, err, c.want)
			}
		})
	}
}

func TestScopesRoundTrip(t *testing.T) {
	for _, scopes := range [][]Scope{{ScopeRead}, {ScopeRead, ScopeWrite, ScopeInference}} {
		if got := SplitScopes(JoinScopes(scopes)); !slices.Equal(got, scopes) {
			t.Fatalf("round trip of %v gave %v", scopes, got)
		}
	}
	if got := SplitScopes(""); got != nil {
		t.Fatalf("empty gave %v", got)
	}
}

func TestAPIKeyUsable(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	past, future := now.Add(-time.Minute), now.Add(time.Minute)
	cases := []struct {
		name string
		key  APIKey
		want bool
	}{
		{"fresh", APIKey{}, true},
		{"expires later", APIKey{ExpiresAt: &future}, true},
		{"expired", APIKey{ExpiresAt: &past}, false},
		{"expires now", APIKey{ExpiresAt: &now}, false},
		{"revoked", APIKey{RevokedAt: &past}, false},
	}
	for _, c := range cases {
		if got := c.key.Usable(now); got != c.want {
			t.Errorf("%s: Usable = %v, want %v", c.name, got, c.want)
		}
	}
}
