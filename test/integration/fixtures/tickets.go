package fixtures

import (
	"fmt"
)

// TestTicket represents a test ticket
type TestTicket struct {
	ID       string
	Data     []byte
	EventID  string
	Metadata map[string]string
}

// SeedTicketsCount is the number of deterministic tickets created by
// POST /api/v1/tickets/seed.
const SeedTicketsCount = 500

// GenerateTicket generates a test ticket with a unique ID.
//
// The ID must match one of the deterministic tickets created by
// POST /api/v1/tickets/seed (TICKET-001 .. TICKET-500), otherwise the
// validator correctly rejects it as "not issued".
//
// The prefix argument is retained for call-site compatibility but no longer
// participates in the ID: every seeded ticket lives in the same namespace, so
// callers that need disjoint batches MUST pass distinct indices. See
// SeededTicketID.
func GenerateTicket(prefix string, index int) *TestTicket {
	ticketID := SeededTicketID(index)

	return &TestTicket{
		ID:      ticketID,
		Data:    []byte(fmt.Sprintf("Test ticket data for %s", ticketID)),
		EventID: fmt.Sprintf("EVENT-%d", index%10),
		Metadata: map[string]string{
			"type":     "integration_test",
			"index":    fmt.Sprintf("%d", index),
			"event_id": fmt.Sprintf("EVENT-%d", index%10),
		},
	}
}

// SeededTicketID maps a 1-based index onto the deterministic seeded ticket
// namespace TICKET-001 .. TICKET-500.
//
// Callers that validate several batches of tickets in one cluster MUST give
// each batch a disjoint index range, otherwise the second batch collides with
// tickets the first batch already validated and the validator correctly
// rejects them as "already validated".
func SeededTicketID(index int) string {
	if index < 1 {
		index = 1
	}
	return fmt.Sprintf("TICKET-%03d", ((index-1)%SeedTicketsCount)+1)
}

// GenerateTickets generates multiple test tickets with unique IDs.
func GenerateTickets(prefix string, count int) []*TestTicket {
	tickets := make([]*TestTicket, count)
	for i := 0; i < count; i++ {
		tickets[i] = GenerateTicket(prefix, i+1)
	}
	return tickets
}

// GenerateDuplicateTicket creates a ticket with the same ID as an existing ticket
func GenerateDuplicateTicket(original *TestTicket) *TestTicket {
	return &TestTicket{
		ID:      original.ID,
		Data:    []byte(fmt.Sprintf("Duplicate data for %s", original.ID)),
		EventID: original.EventID,
		Metadata: map[string]string{
			"type":     "duplicate_test",
			"original": "false",
			"event_id": original.EventID,
		},
	}
}
