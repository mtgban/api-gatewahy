package apiaccess

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A frozen clock far from the wall clock, so a write that read time.Now
// instead of c.Now shows up as years off.
func TestClientClockDrivesExpiriesAndValidFrom(t *testing.T) {
	c := testClient(t)
	ctx := context.Background()
	frozen := time.Date(2020, 3, 1, 12, 0, 0, 0, time.UTC)
	c.Now = func() time.Time { return frozen }

	_, inv, err := c.CreateInvite(ctx, "quarterly", "", time.Hour, "")
	if err != nil {
		t.Fatal(err)
	}
	if !inv.ExpiresAt.Equal(frozen.Add(time.Hour)) {
		t.Errorf("invite expires %v, want %v", inv.ExpiresAt, frozen.Add(time.Hour))
	}

	a, err := c.CreateAccount(ctx, "clock@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	token, err := c.CreateMagicLink(ctx, a.ID, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ConsumeMagicLink(ctx, token, frozen.Add(16*time.Minute)); !errors.Is(err, ErrNotFound) {
		t.Errorf("link consumed past its frozen-clock expiry: %v", err)
	}

	e, err := c.AddEntitlement(ctx, Entitlement{AccountID: a.ID, Source: SourceManual, Games: []string{"magic"}, StoreScope: ScopeAll, Modes: []string{ModeRetail}})
	if err != nil {
		t.Fatal(err)
	}
	if !e.ValidFrom.Equal(frozen) {
		t.Errorf("valid_from %v, want %v", e.ValidFrom, frozen)
	}
}
