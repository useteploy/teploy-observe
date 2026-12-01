package svctoken

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestIncidentScopesInClosedSet(t *testing.T) {
	got, err := NormalizeScopes([]string{ScopeIncidentsAck, ScopeIncidentsRead, ScopeIncidentsRead})
	if err != nil {
		t.Fatalf("normalize incident scopes: %v", err)
	}
	if len(got) != 2 || got[0] != ScopeIncidentsAck || got[1] != ScopeIncidentsRead {
		t.Fatalf("got = %v, want [%s %s]", got, ScopeIncidentsAck, ScopeIncidentsRead)
	}
}

func TestMatchAtRefusesExpiredAndAcceptsLiveAndNoExpiry(t *testing.T) {
	now := int64(1_700_000_000_000)
	noExp := Token{ID: "a", hash: hashToken("obs_svc_noexp"), ExpiresAt: 0}
	future := Token{ID: "b", hash: hashToken("obs_svc_future"), ExpiresAt: now + 60_000}
	exact := Token{ID: "c", hash: hashToken("obs_svc_exact"), ExpiresAt: now}
	past := Token{ID: "d", hash: hashToken("obs_svc_past"), ExpiresAt: now - 1}
	rows := []Token{noExp, future, exact, past}

	if _, ok := matchAt(rows, "obs_svc_noexp", now); !ok {
		t.Error("no-expiry token must match")
	}
	if _, ok := matchAt(rows, "obs_svc_future", now); !ok {
		t.Error("future-expiry token must match")
	}
	if _, ok := matchAt(rows, "obs_svc_exact", now); ok {
		t.Error("token at exact expiry timestamp must be refused")
	}
	if _, ok := matchAt(rows, "obs_svc_past", now); ok {
		t.Error("expired token must be refused")
	}
}

func TestExpiryLifecycleAgainstEngine(t *testing.T) {
	ctx := context.Background()
	s := engineStore(t)
	now := time.Now().UTC()
	s.now = func() time.Time { return now }

	if _, _, err := s.CreateWithExpiry(ctx, "past", "", "root", []string{ScopeIncidentsRead}, now.Add(-time.Second).UnixMilli()); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("past expiry: err = %v, want ErrInvalidRequest", err)
	}
	if _, _, err := s.CreateWithExpiry(ctx, "neg", "", "root", []string{ScopeIncidentsRead}, -10); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("negative expiry: err = %v, want ErrInvalidRequest", err)
	}

	expAt := now.Add(time.Hour).UnixMilli()
	expPlain, expTok, err := s.CreateWithExpiry(ctx, "expiring-svc", "", "root", []string{ScopeIncidentsRead}, expAt)
	if err != nil {
		t.Fatalf("create expiring: %v", err)
	}
	if expTok.ExpiresAt != expAt || expTok.Expired {
		t.Fatalf("created expiring = %+v", expTok)
	}

	noExpPlain, noExpTok, err := s.Create(ctx, "legacy-svc", "", "root", []string{ScopeAlertsRead})
	if err != nil {
		t.Fatalf("create legacy: %v", err)
	}
	if noExpTok.ExpiresAt != 0 || noExpTok.Expired {
		t.Fatalf("created legacy = %+v", noExpTok)
	}

	if _, err := s.Verify(ctx, expPlain); err != nil {
		t.Fatalf("verify before expiry: %v", err)
	}
	if _, err := s.Verify(ctx, noExpPlain); err != nil {
		t.Fatalf("verify legacy: %v", err)
	}

	// Advance past expiry: expiring token fails Verify and shows expired=true in List;
	// legacy no-expiry token keeps working and shows expired=false.
	now = now.Add(2 * time.Hour)
	if _, err := s.Verify(ctx, expPlain); !errors.Is(err, ErrInvalid) {
		t.Fatalf("verify after expiry: err = %v, want ErrInvalid", err)
	}
	if _, err := s.Verify(ctx, noExpPlain); err != nil {
		t.Fatalf("legacy token failed after clock advance: %v", err)
	}

	list, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	foundExp, foundLegacy := false, false
	for _, item := range list {
		if item.ID == expTok.ID {
			foundExp = true
			if item.ExpiresAt != expAt || !item.Expired {
				t.Errorf("listed expiring = %+v, want expires_at=%d expired=true", item, expAt)
			}
		}
		if item.ID == noExpTok.ID {
			foundLegacy = true
			if item.ExpiresAt != 0 || item.Expired {
				t.Errorf("listed legacy = %+v, want expires_at=0 expired=false", item)
			}
		}
	}
	if !foundExp || !foundLegacy {
		t.Fatalf("missing from List: exp=%v legacy=%v", foundExp, foundLegacy)
	}
}
