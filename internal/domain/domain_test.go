package domain

import (
	"testing"
)

func TestStatusTransitions(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		from   NeedStatus
		to     NeedStatus
		wantOK bool
	}{
		{"submitted->allocated", NeedSubmitted, NeedAllocated, true},
		{"submitted->pending", NeedSubmitted, NeedPending, true},
		{"allocated->shipped", NeedAllocated, NeedShipped, true},
		{"allocated->reassigned", NeedAllocated, NeedReassigned, true},
		{"shipped->delivered", NeedShipped, NeedDelivered, true},
		{"delivered->shipped (invalid)", NeedDelivered, NeedShipped, false},
		{"submitted->delivered (invalid)", NeedSubmitted, NeedDelivered, false},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.from.CanTransitionTo(tc.to); got != tc.wantOK {
				t.Fatalf("CanTransitionTo(%s->%s) = %v, want %v", tc.from, tc.to, got, tc.wantOK)
			}
		})
	}
}

func TestLockAndAllocationTransitions(t *testing.T) {
	t.Parallel()
	if !LockActive.CanTransitionTo(LockFulfilled) {
		t.Fatal("active->fulfilled should be allowed")
	}
	if !LockActive.CanTransitionTo(LockRolledBack) {
		t.Fatal("active->rolled_back should be allowed")
	}
	if LockFulfilled.CanTransitionTo(LockRolledBack) {
		t.Fatal("fulfilled->rolled_back should be forbidden")
	}
	if !AllocationCreated.CanTransitionTo(AllocationConfirmed) {
		t.Fatal("created->confirmed should be allowed")
	}
	if !AllocationConfirmed.CanTransitionTo(AllocationFailed) {
		t.Fatal("confirmed->failed should be allowed")
	}
	if AllocationDelivered.CanTransitionTo(AllocationFailed) {
		t.Fatal("delivered->failed should be forbidden")
	}
}

func TestTransportAndDisinfectionTransitions(t *testing.T) {
	t.Parallel()
	if !TransportAssigned.CanTransitionTo(TransportLoading) {
		t.Fatal("assigned->loading should be allowed")
	}
	if !TransportInTransit.CanTransitionTo(TransportFailed) {
		t.Fatal("in_transit->failed should be allowed")
	}
	if TransportDelivered.CanTransitionTo(TransportFailed) {
		t.Fatal("delivered->failed should be forbidden")
	}
	if !DisinfectionPending.CanTransitionTo(DisinfectionAssigned) {
		t.Fatal("pending->assigned should be allowed")
	}
	if !DisinfectionTimeout.CanTransitionTo(DisinfectionPending) {
		t.Fatal("timeout->pending should be allowed for reassign")
	}
	if DisinfectionDone.CanTransitionTo(DisinfectionInProgress) {
		t.Fatal("done->in_progress should be forbidden")
	}
}

func TestParseUrgency(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in    string
		want  UrgencyLevel
		found bool
	}{
		{"low", UrgencyLow, true},
		{"medium", UrgencyMedium, true},
		{"high", UrgencyHigh, true},
		{"critical", UrgencyCritical, true},
		{"bogus", 0, false},
	}
	for _, tc := range cases {
		got, ok := ParseUrgency(tc.in)
		if ok != tc.found || (ok && got != tc.want) {
			t.Fatalf("ParseUrgency(%q) = %v,%v; want %v,%v", tc.in, got, ok, tc.want, tc.found)
		}
	}
	if UrgencyCritical <= UrgencyHigh {
		t.Fatal("critical must rank higher than high")
	}
}

func TestInventoryAvailable(t *testing.T) {
	t.Parallel()
	inv := InventoryItem{Total: 100, Locked: 30}
	if inv.Available() != 70 {
		t.Fatalf("expected 70 available, got %d", inv.Available())
	}
	inv.Locked = 120
	if inv.Available() != 0 {
		t.Fatalf("expected 0 available when over-locked, got %d", inv.Available())
	}
}

func TestFloodZoneReceded(t *testing.T) {
	t.Parallel()
	z := FloodZone{WaterLevel: 2.0, ThresholdLevel: 1.5}
	if z.IsReceded() {
		t.Fatal("water above threshold should not be receded")
	}
	z.WaterLevel = 1.0
	if !z.IsReceded() {
		t.Fatal("water at/below threshold should be receded")
	}
}

func TestNewIDUniqueness(t *testing.T) {
	t.Parallel()
	seen := make(map[string]bool, 1000)
	for i := 0; i < 1000; i++ {
		id := NewID("T")
		if seen[id] {
			t.Fatalf("duplicate id generated: %s", id)
		}
		seen[id] = true
	}
}
