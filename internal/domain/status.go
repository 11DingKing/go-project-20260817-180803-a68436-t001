package domain

// NeedStatus is the lifecycle state of a material need.
type NeedStatus string

const (
	NeedSubmitted  NeedStatus = "submitted"  // just submitted, awaiting matching
	NeedPending    NeedStatus = "pending"    // could not be matched, awaiting stock
	NeedAllocated  NeedStatus = "allocated"  // matched and locked, allocation order created
	NeedShipped    NeedStatus = "shipped"    // warehouse shipped, in transport
	NeedDelivered  NeedStatus = "delivered"  // received by district
	NeedReassigned NeedStatus = "reassigned" // transport failed, awaiting re-allocation
)

var needTransitions = map[NeedStatus][]NeedStatus{
	NeedSubmitted:  {NeedAllocated, NeedPending},
	NeedPending:    {NeedAllocated},
	NeedAllocated:  {NeedShipped, NeedReassigned, NeedPending},
	NeedShipped:    {NeedDelivered, NeedReassigned},
	NeedReassigned: {NeedAllocated, NeedPending},
	NeedDelivered:  {},
}

// CanTransitionTo reports whether a need may move from its current status to
// the target status.
func (s NeedStatus) CanTransitionTo(target NeedStatus) bool {
	for _, t := range needTransitions[s] {
		if t == target {
			return true
		}
	}
	return false
}

// LockStatus is the lifecycle state of an inventory lock.
type LockStatus string

const (
	LockActive     LockStatus = "active"      // reserved, awaiting fulfillment
	LockFulfilled  LockStatus = "fulfilled"   // consumed on successful delivery
	LockRolledBack LockStatus = "rolled_back" // released after transport failure
)

var lockTransitions = map[LockStatus][]LockStatus{
	LockActive:     {LockFulfilled, LockRolledBack},
	LockFulfilled:  {},
	LockRolledBack: {},
}

// CanTransitionTo reports whether a lock may move to the target status.
func (s LockStatus) CanTransitionTo(target LockStatus) bool {
	for _, t := range lockTransitions[s] {
		if t == target {
			return true
		}
	}
	return false
}

// AllocationStatus is the lifecycle state of an allocation order.
type AllocationStatus string

const (
	AllocationCreated   AllocationStatus = "created"   // matched, awaiting warehouse confirmation
	AllocationConfirmed AllocationStatus = "confirmed" // warehouse confirmed, shipping
	AllocationShipped   AllocationStatus = "shipped"   // handed to transport
	AllocationDelivered AllocationStatus = "delivered" // delivered to district
	AllocationFailed    AllocationStatus = "failed"    // transport failed, rolled back
)

var allocationTransitions = map[AllocationStatus][]AllocationStatus{
	AllocationCreated:   {AllocationConfirmed, AllocationFailed},
	AllocationConfirmed: {AllocationShipped, AllocationFailed},
	AllocationShipped:   {AllocationDelivered, AllocationFailed},
	AllocationDelivered: {},
	AllocationFailed:    {},
}

// CanTransitionTo reports whether an allocation may move to the target status.
func (s AllocationStatus) CanTransitionTo(target AllocationStatus) bool {
	for _, t := range allocationTransitions[s] {
		if t == target {
			return true
		}
	}
	return false
}

// TransportStatus is the lifecycle state of a transport task.
type TransportStatus string

const (
	TransportAssigned  TransportStatus = "assigned"   // created, awaiting loading
	TransportLoading   TransportStatus = "loading"    // transport team loading
	TransportInTransit TransportStatus = "in_transit" // on the way
	TransportDelivered TransportStatus = "delivered"  // arrived at district
	TransportFailed    TransportStatus = "failed"     // road blocked or other failure
)

var transportTransitions = map[TransportStatus][]TransportStatus{
	TransportAssigned:  {TransportLoading, TransportFailed},
	TransportLoading:   {TransportInTransit, TransportFailed},
	TransportInTransit: {TransportDelivered, TransportFailed},
	TransportDelivered: {},
	TransportFailed:    {},
}

// CanTransitionTo reports whether a transport task may move to the target
// status.
func (s TransportStatus) CanTransitionTo(target TransportStatus) bool {
	for _, t := range transportTransitions[s] {
		if t == target {
			return true
		}
	}
	return false
}

// DisinfectionStatus is the lifecycle state of a disinfection task.
type DisinfectionStatus string

const (
	DisinfectionPending    DisinfectionStatus = "pending"     // created, awaiting team
	DisinfectionAssigned   DisinfectionStatus = "assigned"    // assigned to a team
	DisinfectionInProgress DisinfectionStatus = "in_progress" // team executing
	DisinfectionDone       DisinfectionStatus = "done"        // completed
	DisinfectionTimeout    DisinfectionStatus = "timeout"     // exceeded deadline, pending reassign
)

var disinfectionTransitions = map[DisinfectionStatus][]DisinfectionStatus{
	DisinfectionPending:    {DisinfectionAssigned},
	DisinfectionAssigned:   {DisinfectionInProgress, DisinfectionTimeout},
	DisinfectionInProgress: {DisinfectionDone, DisinfectionTimeout},
	DisinfectionTimeout:    {DisinfectionPending, DisinfectionAssigned},
	DisinfectionDone:       {},
}

// CanTransitionTo reports whether a disinfection task may move to the target
// status.
func (s DisinfectionStatus) CanTransitionTo(target DisinfectionStatus) bool {
	for _, t := range disinfectionTransitions[s] {
		if t == target {
			return true
		}
	}
	return false
}
