package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/useteploy/teploy-observe/internal/ingest"
)

// fakeRatelimitStore stands in for the sites store behind the ratelimit
// handler: it records caps, or refuses them all while err is set.
type fakeRatelimitStore struct {
	err  error
	caps map[string]int
}

func (f *fakeRatelimitStore) SetRatelimit(_ context.Context, siteID string, ratePerSecond int) error {
	if f.err != nil {
		return f.err
	}
	f.caps[siteID] = ratePerSecond
	return nil
}

// AUDIT_OPEN ("known-key bucket"): a cap set through the API reaches both
// limiters in the same request - the per-site buckets and the pre-auth
// known-key bucket, which used to wait for a restart - and only once the
// store has it. A change the store refused, or one the handler rejects,
// moves neither.
func TestSetSiteRatelimitMovesBothLimitersOnlyAfterTheStore(t *testing.T) {
	siteCaps := ingest.NewRateLimiter(100, time.Second, 200)
	preAuth := ingest.NewPreAuthLimiter(100, 0)
	preAuth.TrackSiteCaps(siteCaps)
	store := &fakeRatelimitStore{caps: map[string]int{}}
	set := setSiteRatelimitHandler(store, siteCaps)
	bothSay := func(want int) {
		t.Helper()
		if got := siteCaps.MaxSiteCap(); got != want {
			t.Fatalf("largest site cap is %d, want %d", got, want)
		}
		if got := preAuth.KnownKeyRate(); got != want {
			t.Fatalf("known-key rate is %d, want %d", got, want)
		}
	}
	ctx := context.Background()

	got, err := set(ctx, setSiteRatelimitInput{SiteID: "busy", RatePerSecond: 2000})
	if err != nil || got != (setSiteRatelimitResult{SiteID: "busy", RatePerSecond: 2000}) {
		t.Fatalf("raising the cap: %+v, %v", got, err)
	}
	if store.caps["busy"] != 2000 {
		t.Fatalf("the store has cap %d, want 2000", store.caps["busy"])
	}
	bothSay(2000)

	store.err = errors.New("store unavailable")
	if _, err := set(ctx, setSiteRatelimitInput{SiteID: "busy", RatePerSecond: 5}); err == nil {
		t.Fatal("a cap the store refused was reported as set")
	}
	bothSay(2000)

	if _, err := set(ctx, setSiteRatelimitInput{SiteID: "busy", RatePerSecond: -1}); err == nil {
		t.Fatal("a negative cap was accepted")
	}
	bothSay(2000)
}
