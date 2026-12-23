package repository

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestIntegration_CooldownBackoffConcurrent(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	cleanTables(t, db)
	var id int
	if err := db.Pool.QueryRow(ctx, `INSERT INTO proxies (address, protocol) VALUES ('127.0.0.1:9988', 'http') RETURNING id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	for _, domain := range []bool{false, true} {
		repo := NewProxyRepository(db)
		results := make(chan cooldownBackoff, 4)
		errors := make(chan error, 4)
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, state, err := repo.backoffCooldown(ctx, id, "example.com", 6*time.Hour, "", false, domain)
				results <- state
				errors <- err
			}()
		}
		wg.Wait()
		close(results)
		close(errors)
		for err := range errors {
			if err != nil {
				t.Fatal(err)
			}
		}
		seen := map[int]bool{}
		for state := range results {
			seen[state.failures] = true
		}
		if len(seen) != 4 || !seen[4] {
			t.Fatalf("concurrent increments lost: %v", seen)
		}
	}
}

// Regression (2026-12-16): one afternoon of Airbnb 429s excluded 155 proxies for
// good, so only callers that ask for exclusion get it.
func TestIntegration_FourthStrikeExcludesOnlyOnRequest(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	cleanTables(t, db)
	var id int
	if err := db.Pool.QueryRow(ctx, `INSERT INTO proxies (address, protocol) VALUES ('127.0.0.1:9988', 'http') RETURNING id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	repo := NewProxyRepository(db)
	for _, exclude := range []bool{false, true} {
		domain := map[bool]string{false: "lasts-a-day.com", true: "excluded.com"}[exclude]
		for strike, hours := range []float64{0.5, 1, 2, 24, 24} {
			_, state, err := repo.backoffCooldown(ctx, id, domain, 30*time.Minute, "", exclude, true)
			if err != nil {
				t.Fatal(err)
			}
			excluded := exclude && strike >= 3
			if state.invalid != excluded {
				t.Fatalf("exclude=%v strike %d: invalid=%v", exclude, strike+1, state.invalid)
			}
			if got := time.Until(state.until).Hours(); !excluded && (got < hours-0.1 || got > hours+0.1) {
				t.Fatalf("exclude=%v strike %d: %.2fh, want %.1fh", exclude, strike+1, got, hours)
			}
		}
	}
}
