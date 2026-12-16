package authguard

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/neutron-build/neutron/go/nucleus"
	"github.com/useteploy/teploy-observe/internal/auth"
	"github.com/useteploy/teploy-observe/internal/nucleustest"
	"github.com/useteploy/teploy-observe/internal/schema"
)

// Review of the 2026-12 security fixes, item 2: with the key index, junk
// keys never reach the store and a valid key is never refused because a
// flood spent the global budget - after a restart, for a just-minted key,
// or for a key that has not been used for hours.

type fakeLister struct {
	mu     sync.Mutex
	keys   map[string]bool
	err    error
	calls  int
	during func() // runs inside ActiveKeyHashes, to race a change
}

func (f *fakeLister) ActiveKeyHashes(context.Context) ([][32]byte, error) {
	f.mu.Lock()
	f.calls++
	during, err := f.during, f.err
	var out [][32]byte
	for k, ok := range f.keys {
		if ok {
			out = append(out, sha256.Sum256([]byte(k)))
		}
	}
	f.mu.Unlock()
	if during != nil {
		during()
	}
	return out, err
}

func (f *fakeLister) set(k string, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys[k] = ok
}

func TestKeyIndexKeepsJunkOffTheStoreAndValidKeysUnshed(t *testing.T) {
	in := &fakeInner{good: map[string]auth.ValidatedKey{"cron": {SiteID: "s"}, "page": {SiteID: "p"}}}
	ls := &fakeLister{keys: map[string]bool{"cron": true, "page": true}}
	now := time.Unix(20000, 0)
	g := New(in, Config{Index: ls, GlobalFailuresPerSecond: 10, FailuresPerMinute: 5, Now: func() time.Time { return now }})
	if err := g.RefreshIndex(context.Background()); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 5000; i++ {
		_, err := g.Validate(context.Background(), fmt.Sprintf("junk-%d", i), fmt.Sprintf("10.2.%d.%d", i/250, i%250))
		if err == nil || errors.Is(err, ErrTooManyAttempts) {
			t.Fatalf("junk key %d: %v, want an invalid-key refusal", i, err)
		}
	}
	if in.calls.Load() != 0 {
		t.Fatalf("junk keys reached the store %d times", in.calls.Load())
	}
	// "cron" has never validated in this process (a restart, or an hourly
	// job): it is in the index, so no budget applies to it - even from an
	// address that just sent junk.
	if v, err := g.Validate(context.Background(), "cron", "10.2.0.1"); err != nil || v.SiteID != "s" {
		t.Fatalf("valid key refused during a flood: %v %v", v, err)
	}
	if !g.KnownGood("page") || g.KnownGood("junk-1") {
		t.Fatal("KnownGood must follow the index")
	}

	// A key minted after the load works at once (KeysChanged), and a key
	// revoked after the load stops working at once (store check) and drops
	// out of the index.
	in.good["new"] = auth.ValidatedKey{SiteID: "n"}
	ls.set("new", true)
	g.KeysChanged(context.Background())
	if _, err := g.Validate(context.Background(), "new", "10.3.0.1"); err != nil {
		t.Fatalf("just-minted key: %v", err)
	}
	delete(in.good, "page")
	if _, err := g.Validate(context.Background(), "page", "10.3.0.1"); err == nil {
		t.Fatal("revoked key accepted")
	}
	if g.KnownGood("page") {
		t.Fatal("revoked key still in the index")
	}
	st := g.Stats()
	if st.IndexRejected != 5000 || !st.IndexFresh || st.IndexKeys != 2 {
		t.Fatalf("stats: %+v", st)
	}

	// An index that has not refreshed for IndexMaxAge is no longer trusted
	// to refuse: unknown keys go back to the budgeted lookup path.
	now = now.Add(DefaultIndexMaxAge + time.Second)
	before := in.calls.Load()
	_, _ = g.Validate(context.Background(), "unknown-after-stale", "10.4.0.1")
	if in.calls.Load() != before+1 {
		t.Fatal("stale index still refusing without a lookup")
	}
}

// A load that started before a key change must not install a set that
// misses the change; until the change's own reload lands, the guard falls
// back to lookups rather than refusing the new key.
func TestKeyIndexLoadRacingAChange(t *testing.T) {
	in := &fakeInner{good: map[string]auth.ValidatedKey{"old": {SiteID: "s"}, "minted": {SiteID: "s"}}}
	ls := &fakeLister{keys: map[string]bool{"old": true}}
	g := New(in, Config{Index: ls})
	ls.during = func() {
		ls.mu.Lock()
		ls.during = nil
		ls.mu.Unlock()
		// The change lands while this load is in flight. Its own reload
		// fails, so only the gen check protects the new key.
		g.mu.Lock()
		g.idxGen++
		g.idxAt = time.Time{}
		g.mu.Unlock()
	}
	if err := g.RefreshIndex(context.Background()); err != nil {
		t.Fatal(err)
	}
	if g.Stats().IndexFresh {
		t.Fatal("a load that raced a change was installed")
	}
	if _, err := g.Validate(context.Background(), "minted", "10.5.0.1"); err != nil {
		t.Fatalf("new key refused while the index reloads: %v", err)
	}
}

// Against a real store: the index holds minted keys, drops revoked ones,
// and the AuthService change hook reloads it on mint and revoke.
func TestKeyIndexFollowsTheStore(t *testing.T) {
	dsn := nucleustest.DSN(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db, err := nucleus.Connect(ctx, dsn)
	if err != nil {
		t.Skipf("nucleus not reachable at %s - skipping", dsn)
	}
	defer db.Close()
	if err := schema.Apply(ctx, db); err != nil {
		t.Fatalf("apply schema: %v", err)
	}
	svc := auth.NewAuthService(db, "test-secret-test-secret-test-secret!", slog.New(slog.NewTextHandler(io.Discard, nil)))
	g := New(svc, Config{Index: svc})
	svc.OnAPIKeysChanged(g.KeysChanged)
	if err := g.RefreshIndex(ctx); err != nil {
		t.Fatalf("load: %v", err)
	}

	site := "keyidx_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	if _, err := db.SQL().Exec(ctx,
		`INSERT INTO sites (site_id, tenant_id, domain, name, created_at, session_salt)
		 VALUES ($1, 'default', '', 'key index test', $2, $3)`,
		site, strconv.FormatInt(time.Now().UnixMilli(), 10), site+"-salt"); err != nil {
		t.Fatalf("plant site: %v", err)
	}
	key, info, err := svc.CreateAPIKey(ctx, site, "index", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !g.Stats().IndexFresh || !g.KnownGood(key) {
		t.Fatal("minted key not in the reloaded index")
	}
	if v, err := g.Validate(ctx, key, "192.0.2.1"); err != nil || v.SiteID != site {
		t.Fatalf("validate: %v %v", v, err)
	}
	before := g.Stats().StoreLookups
	if _, err := g.Validate(ctx, "obs_"+strconv.FormatInt(time.Now().UnixNano(), 16), "192.0.2.1"); err == nil {
		t.Fatal("junk accepted")
	}
	if g.Stats().StoreLookups != before {
		t.Fatal("junk key reached the store with a fresh index")
	}
	if err := svc.RevokeAPIKey(ctx, info.KeyID); err != nil {
		t.Fatal(err)
	}
	if g.KnownGood(key) {
		t.Fatal("revoked key still in the index")
	}
	if _, err := g.Validate(ctx, key, "192.0.2.1"); err == nil {
		t.Fatal("revoked key accepted")
	}
}
