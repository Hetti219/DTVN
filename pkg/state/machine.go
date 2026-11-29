package state

import (
	"fmt"
	"sync"
	"time"
)

// TicketState represents the state of a ticket
type TicketState string

const (
	StateIssued    TicketState = "ISSUED"
	StatePending   TicketState = "PENDING"
	StateValidated TicketState = "VALIDATED"
	StateConsumed  TicketState = "CONSUMED"
	StateDisputed  TicketState = "DISPUTED"
)

// Ticket represents a ticket with its state
type Ticket struct {
	ID          string
	State       TicketState
	Data        []byte
	ValidatorID string
	Timestamp   int64
	VectorClock *VectorClock
	Metadata    map[string]string
}

// StateTransition represents a state transition
type StateTransition struct {
	TicketID    string
	FromState   TicketState
	ToState     TicketState
	ValidatorID string
	Timestamp   int64
	VectorClock *VectorClock
}

// StateMachine manages ticket states and transitions
type StateMachine struct {
	nodeID        string
	currentState  map[string]*Ticket
	transitions   []StateTransition
	vectorClock   *VectorClock
	mu            sync.RWMutex
	handlers      []StateChangeHandler
	publishUpdate func(ticketID string, state TicketState, validatorID string, timestamp int64) error
}

// StateChangeHandler is called when a state changes
type StateChangeHandler func(*Ticket, TicketState, TicketState) error

// NewStateMachine creates a new state machine
func NewStateMachine(nodeID string) *StateMachine {
	return &StateMachine{
		nodeID:       nodeID,
		currentState: make(map[string]*Ticket),
		transitions:  make([]StateTransition, 0),
		vectorClock:  NewVectorClock(nodeID),
	}
}

// IssueTicket creates a new ticket in ISSUED state (pre-event setup).
// This represents a ticket that has been sold/purchased and is awaiting validation at the gate.
func (sm *StateMachine) IssueTicket(ticketID string, data []byte) error {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	if _, exists := sm.currentState[ticketID]; exists {
		return fmt.Errorf("ticket %s already exists", ticketID)
	}

	ticket := &Ticket{
		ID:          ticketID,
		State:       StateIssued,
		Data:        data,
		ValidatorID: "",
		Timestamp:   time.Now().Unix(),
		VectorClock: sm.vectorClock.Copy(),
		Metadata:    make(map[string]string),
	}
	sm.currentState[ticketID] = ticket

	return nil
}

// SeedTickets bulk-loads tickets in ISSUED state, skipping any that already exist.
// Returns the number of newly seeded tickets.
func (sm *StateMachine) SeedTickets(tickets []*Ticket) (int, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	seeded := 0
	for _, t := range tickets {
		if _, exists := sm.currentState[t.ID]; exists {
			continue
		}
		sm.currentState[t.ID] = &Ticket{
			ID:          t.ID,
			State:       StateIssued,
			Data:        t.Data,
			ValidatorID: "",
			Timestamp:   t.Timestamp,
			VectorClock: sm.vectorClock.Copy(),
			Metadata:    copyMetadata(t.Metadata),
		}
		seeded++
	}

	return seeded, nil
}

// ValidateTicket validates a ticket and transitions it from ISSUED to VALIDATED state.
// The ticket must already exist
func (sm *StateMachine) ValidateTicket(ticketID, validatorID string, data []byte) error {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	// Ticket must exist — it should have been issued (sold) before validation
	ticket, exists := sm.currentState[ticketID]
	if !exists {
		return fmt.Errorf("ticket %s not found — ticket must be issued before validation", ticketID)
	}

	// Only ISSUED tickets can be validated — use switch for clarity and efficiency
	switch ticket.State {
	case StateIssued:
		// OK, proceed
	case StateValidated:
		return fmt.Errorf("ticket %s already validated", ticketID)
	case StateConsumed:
		return fmt.Errorf("ticket %s already consumed", ticketID)
	case StateDisputed:
		return fmt.Errorf("ticket %s is disputed", ticketID)
	default:
		return fmt.Errorf("ticket %s cannot be validated (current state: %s)", ticketID, ticket.State)
	}

	// Transition to VALIDATED
	oldState := ticket.State
	ticket.State = StateValidated
	ticket.ValidatorID = validatorID
	ticket.Timestamp = time.Now().Unix()

	// Increment vector clock
	sm.vectorClock.Increment()
	ticket.VectorClock = sm.vectorClock.Copy()

	// Record transition
	transition := StateTransition{
		TicketID:    ticketID,
		FromState:   oldState,
		ToState:     StateValidated,
		ValidatorID: validatorID,
		Timestamp:   ticket.Timestamp,
		VectorClock: ticket.VectorClock.Copy(),
	}
	sm.transitions = append(sm.transitions, transition)

	// Call handlers
	for _, handler := range sm.handlers {
		if err := handler(ticket, oldState, StateValidated); err != nil {
			return fmt.Errorf("handler error: %w", err)
		}
	}

	// Publish state update via gossip SYNCHRONOUSLY
	if sm.publishUpdate != nil {
		if err := sm.publishUpdate(ticketID, StateValidated, validatorID, ticket.Timestamp); err != nil {
			// Log the error but don't fail
			fmt.Printf("Warning: Failed to publish state update (will retry via anti-entropy): %v\n", err)
		}
	}

	return nil
}

// ConsumeTicket marks a ticket as consumed
func (sm *StateMachine) ConsumeTicket(ticketID, validatorID string) error {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	ticket, exists := sm.currentState[ticketID]
	if !exists {
		return fmt.Errorf("ticket %s not found", ticketID)
	}

	if ticket.State != StateValidated {
		return fmt.Errorf("ticket %s is not validated (current state: %s)", ticketID, ticket.State)
	}

	// Transition to CONSUMED
	oldState := ticket.State
	ticket.State = StateConsumed
	ticket.Timestamp = time.Now().Unix()

	// Increment vector clock
	sm.vectorClock.Increment()
	ticket.VectorClock = sm.vectorClock.Copy()

	// Record transition
	transition := StateTransition{
		TicketID:    ticketID,
		FromState:   oldState,
		ToState:     StateConsumed,
		ValidatorID: validatorID,
		Timestamp:   ticket.Timestamp,
		VectorClock: ticket.VectorClock.Copy(),
	}
	sm.transitions = append(sm.transitions, transition)

	// Call handlers
	for _, handler := range sm.handlers {
		if err := handler(ticket, oldState, StateConsumed); err != nil {
			return fmt.Errorf("handler error: %w", err)
		}
	}

	// Publish state update via gossip
	if sm.publishUpdate != nil {
		if err := sm.publishUpdate(ticketID, StateConsumed, validatorID, ticket.Timestamp); err != nil {
			fmt.Printf("Warning: Failed to publish consume update (will retry via anti-entropy): %v\n", err)
		}
	}

	return nil
}

// DisputeTicket marks a ticket as disputed
func (sm *StateMachine) DisputeTicket(ticketID, validatorID string) error {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	ticket, exists := sm.currentState[ticketID]
	if !exists {
		return fmt.Errorf("ticket %s not found", ticketID)
	}

	if ticket.State != StateValidated {
		return fmt.Errorf("cannot dispute ticket %s in state %s: only a VALIDATED ticket can be disputed",
			ticketID, ticket.State)
	}

	// Transition to DISPUTED
	oldState := ticket.State
	ticket.State = StateDisputed
	ticket.Timestamp = time.Now().Unix()

	// Increment vector clock
	sm.vectorClock.Increment()
	ticket.VectorClock = sm.vectorClock.Copy()

	// Record transition
	transition := StateTransition{
		TicketID:    ticketID,
		FromState:   oldState,
		ToState:     StateDisputed,
		ValidatorID: validatorID,
		Timestamp:   ticket.Timestamp,
		VectorClock: ticket.VectorClock.Copy(),
	}
	sm.transitions = append(sm.transitions, transition)

	// Call handlers
	for _, handler := range sm.handlers {
		if err := handler(ticket, oldState, StateDisputed); err != nil {
			return fmt.Errorf("handler error: %w", err)
		}
	}

	// Publish state update via gossip
	if sm.publishUpdate != nil {
		if err := sm.publishUpdate(ticketID, StateDisputed, validatorID, ticket.Timestamp); err != nil {
			fmt.Printf("Warning: Failed to publish dispute update (will retry via anti-entropy): %v\n", err)
		}
	}

	return nil
}

// GetTicket returns the current state of a ticket
func (sm *StateMachine) GetTicket(ticketID string) (*Ticket, error) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	ticket, exists := sm.currentState[ticketID]
	if !exists {
		return nil, fmt.Errorf("ticket %s not found", ticketID)
	}

	// Return a copy
	return &Ticket{
		ID:          ticket.ID,
		State:       ticket.State,
		Data:        ticket.Data,
		ValidatorID: ticket.ValidatorID,
		Timestamp:   ticket.Timestamp,
		VectorClock: ticket.VectorClock.Copy(),
		Metadata:    copyMetadata(ticket.Metadata),
	}, nil
}

// GetAllTickets returns all tickets
func (sm *StateMachine) GetAllTickets() []*Ticket {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	tickets := make([]*Ticket, 0, len(sm.currentState))
	for _, ticket := range sm.currentState {
		tickets = append(tickets, &Ticket{
			ID:          ticket.ID,
			State:       ticket.State,
			Data:        ticket.Data,
			ValidatorID: ticket.ValidatorID,
			Timestamp:   ticket.Timestamp,
			VectorClock: ticket.VectorClock.Copy(),
			Metadata:    copyMetadata(ticket.Metadata),
		})
	}
	return tickets
}

// GetTransitions returns all state transitions
func (sm *StateMachine) GetTransitions() []StateTransition {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	transitions := make([]StateTransition, len(sm.transitions))
	copy(transitions, sm.transitions)
	return transitions
}

// canTransition reports whether from -> to is a legal ticket transition.
// CONSUMED and DISPUTED are terminal; a ticket must be VALIDATED before it can
// be consumed or disputed.
func (sm *StateMachine) canTransition(from, to TicketState) bool {
	switch from {
	case StateIssued:
		return to == StateValidated
	case StateValidated:
		return to == StateConsumed || to == StateDisputed
	default:
		return false
	}
}

// MergeState merges state received from another node. Remote peers may only
// move a ticket along a legal edge; a new ticket claiming a state that is not
// reachable directly from ISSUED is normalised instead of trusted.
func (sm *StateMachine) MergeState(tickets []*Ticket) error {
	return sm.mergeState(tickets, false)
}

// RestoreState loads locally persisted tickets. Unlike MergeState it trusts
// the stored state: it was already accepted before the node shut down.
func (sm *StateMachine) RestoreState(tickets []*Ticket) error {
	return sm.mergeState(tickets, true)
}

func (sm *StateMachine) mergeState(tickets []*Ticket, trustNew bool) error {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	for _, remoteTicket := range tickets {
		remoteVC := remoteTicket.VectorClock
		if remoteVC == nil {
			remoteVC = NewVectorClock(sm.nodeID)
		}

		localTicket, exists := sm.currentState[remoteTicket.ID]

		if !exists {
			state := remoteTicket.State
			if !trustNew && !sm.canTransition(StateIssued, state) {
				fmt.Printf("StateMachine: rejecting illegal remote state %s for ticket %s, normalising to ISSUED\n",
					state, remoteTicket.ID)
				state = StateIssued
			}

			sm.currentState[remoteTicket.ID] = &Ticket{
				ID:          remoteTicket.ID,
				State:       state,
				Data:        remoteTicket.Data,
				ValidatorID: remoteTicket.ValidatorID,
				Timestamp:   remoteTicket.Timestamp,
				VectorClock: remoteVC.Copy(),
				Metadata:    copyMetadata(remoteTicket.Metadata),
			}
			continue
		}

		// Same-state updates carry newer clocks and attribution; anything else
		// must be a legal edge or it is ignored.
		if remoteTicket.State != localTicket.State &&
			!sm.canTransition(localTicket.State, remoteTicket.State) {
			fmt.Printf("StateMachine: rejecting illegal remote transition %s -> %s for ticket %s\n",
				localTicket.State, remoteTicket.State, remoteTicket.ID)
			continue
		}

		// Compare vector clocks to determine which state is newer
		comparison := localTicket.VectorClock.Compare(remoteVC)

		switch comparison {
		case Concurrent:
			// Conflict resolution: use ticket with higher timestamp
			if remoteTicket.Timestamp > localTicket.Timestamp {
				localTicket.State = remoteTicket.State
				localTicket.ValidatorID = remoteTicket.ValidatorID
				localTicket.Timestamp = remoteTicket.Timestamp
				localTicket.VectorClock = remoteVC.Copy()
			}
		case Before:
			// Remote is newer, update local
			localTicket.State = remoteTicket.State
			localTicket.ValidatorID = remoteTicket.ValidatorID
			localTicket.Timestamp = remoteTicket.Timestamp
			localTicket.VectorClock = remoteVC.Copy()
		case After, Equal:
			// Local is newer or equal, keep local state
			continue
		}
	}

	// Merge vector clocks
	for _, remoteTicket := range tickets {
		if remoteTicket.VectorClock != nil {
			sm.vectorClock.Merge(remoteTicket.VectorClock)
		}
	}

	return nil
}

// RegisterHandler registers a state change handler
func (sm *StateMachine) RegisterHandler(handler StateChangeHandler) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.handlers = append(sm.handlers, handler)
}

// RegisterPublisher registers a state update publisher for gossip
func (sm *StateMachine) RegisterPublisher(publisher func(ticketID string, state TicketState, validatorID string, timestamp int64) error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.publishUpdate = publisher
}

// GetVectorClock returns a copy of the current vector clock
func (sm *StateMachine) GetVectorClock() *VectorClock {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.vectorClock.Copy()
}

// HasTicket checks if a ticket exists in the state
func (sm *StateMachine) HasTicket(ticketID string) bool {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	_, exists := sm.currentState[ticketID]
	return exists
}

// SyncTicket synchronizes a ticket from another node (bypassing consensus)
// This is used when a node joins and needs to catch up with existing state
func (sm *StateMachine) SyncTicket(ticketID, validatorID string, data []byte) error {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	// Check if ticket already exists
	if _, exists := sm.currentState[ticketID]; exists {
		return fmt.Errorf("ticket %s already exists", ticketID)
	}

	// Create ticket directly in validated state
	ticket := &Ticket{
		ID:          ticketID,
		State:       StateValidated,
		Data:        data,
		ValidatorID: validatorID,
		Timestamp:   time.Now().Unix(),
		VectorClock: sm.vectorClock.Copy(),
		Metadata:    make(map[string]string),
	}

	// Add synced flag to metadata
	ticket.Metadata["synced"] = "true"
	ticket.Metadata["synced_from"] = validatorID

	// Store ticket
	sm.currentState[ticketID] = ticket

	// Record transition
	sm.transitions = append(sm.transitions, StateTransition{
		TicketID:    ticketID,
		FromState:   StateIssued,
		ToState:     StateValidated,
		ValidatorID: validatorID,
		Timestamp:   ticket.Timestamp,
	})

	// Notify handlers (but not publishers - this is already published elsewhere)
	for _, handler := range sm.handlers {
		if err := handler(ticket, StateIssued, StateValidated); err != nil {
			return fmt.Errorf("handler error: %w", err)
		}
	}

	return nil
}

// StateNotifier provides event-driven notifications for ticket state changes.
// Callers subscribe for a specific ticket ID and receive a notification on the
// returned channel when that ticket's state changes. This avoids busy-polling.
type StateNotifier struct {
	mu          sync.Mutex
	subscribers map[string][]chan TicketState
}

// NewStateNotifier creates a new StateNotifier.
func NewStateNotifier() *StateNotifier {
	return &StateNotifier{
		subscribers: make(map[string][]chan TicketState),
	}
}

// Subscribe returns a channel that will receive the new state when the given
// ticket transitions. The caller must call Unsubscribe when done to avoid leaks.
func (sn *StateNotifier) Subscribe(ticketID string) chan TicketState {
	ch := make(chan TicketState, 1)
	sn.mu.Lock()
	sn.subscribers[ticketID] = append(sn.subscribers[ticketID], ch)
	sn.mu.Unlock()
	return ch
}

// Unsubscribe removes a previously registered channel for a ticket.
func (sn *StateNotifier) Unsubscribe(ticketID string, ch chan TicketState) {
	sn.mu.Lock()
	defer sn.mu.Unlock()
	subs := sn.subscribers[ticketID]
	for i, s := range subs {
		if s == ch {
			sn.subscribers[ticketID] = append(subs[:i], subs[i+1:]...)
			break
		}
	}
	if len(sn.subscribers[ticketID]) == 0 {
		delete(sn.subscribers, ticketID)
	}
}

// Notify sends the new state to all subscribers of a ticket.
func (sn *StateNotifier) Notify(ticketID string, newState TicketState) {
	sn.mu.Lock()
	subs := sn.subscribers[ticketID]
	// Copy so we can release the lock before sending.
	copied := make([]chan TicketState, len(subs))
	copy(copied, subs)
	sn.mu.Unlock()

	for _, ch := range copied {
		select {
		case ch <- newState:
		default:
			// Channel full — subscriber will see the state on next check.
		}
	}
}

// Helper functions

func copyMetadata(metadata map[string]string) map[string]string {
	result := make(map[string]string, len(metadata))
	for k, v := range metadata {
		result[k] = v
	}
	return result
}
