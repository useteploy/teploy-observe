package auth

import (
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/useteploy/teploy-observe/internal/principals"
)

func TestHashPasswordUsesCost12(t *testing.T) {
	if principals.BcryptCost != 12 {
		t.Fatalf("BcryptCost = %d, want 12", principals.BcryptCost)
	}
	h, err := hashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := bcrypt.Cost([]byte(h)); c != 12 {
		t.Fatalf("hash cost = %d, want 12", c)
	}
}

// A hash stored at the old default cost (10) still logs in, is upgraded to
// the current cost, and the upgrade does not revoke sessions.
func TestLogin_RehashesLowCostHash(t *testing.T) {
	ctx, db, done := connect(t)
	defer done()
	svc := testService(db)

	username := uniqueSite("rehash")
	old, err := bcrypt.GenerateFromPassword([]byte("legacy-password-1"), bcrypt.DefaultCost)
	if err != nil {
		t.Fatal(err)
	}
	p, err := svc.Principals().CreateLocal(ctx, username, "", string(old), RoleViewer, "", principals.OriginCreated)
	if err != nil {
		t.Fatalf("seed principal: %v", err)
	}
	defer db.SQL().Exec(ctx, "DELETE FROM principals WHERE id = $1", p.ID)

	if _, err := svc.Login(ctx, username, "legacy-password-1"); err != nil {
		t.Fatalf("legacy-cost login: %v", err)
	}
	after, err := svc.Principals().ByID(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := bcrypt.Cost([]byte(after.PasswordHash)); c != principals.BcryptCost {
		t.Fatalf("stored cost after login = %d, want %d", c, principals.BcryptCost)
	}
	if after.TokenVersion != p.TokenVersion {
		t.Fatal("a rehash must not revoke sessions (token_version moved)")
	}
	if _, err := svc.Login(ctx, username, "legacy-password-1"); err != nil {
		t.Fatalf("login after rehash: %v", err)
	}
}
