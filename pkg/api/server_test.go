package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// MockValidator implements ValidatorInterface for testing
type MockValidator struct {
	mu            sync.RWMutex
	tickets       map[string]interface{}
	validateError error
	consumeError  error
	disputeError  error
	getTicketErr  error
	getPeersErr   error
	getConfigErr  error
	stats         map[string]interface{}
	blockedPeer   string
	unblockedPeer string
}

func NewMockValidator() *MockValidator {
	return &MockValidator{
		tickets: make(map[string]interface{}),
		stats: map[string]interface{}{
			"total_validations": 10,
			"consensus_rounds":  5,
		},
	}
}

func (m *MockValidator) ValidateTicket(ticketID string, data []byte) error {
	if m.validateError != nil {
		return m.validateError
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tickets[ticketID] = map[string]interface{}{
		"id":    ticketID,
		"state": "VALIDATED",
		"data":  string(data),
	}
	return nil
}

func (m *MockValidator) ConsumeTicket(ticketID string) error {
	if m.consumeError != nil {
		return m.consumeError
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if ticket, ok := m.tickets[ticketID]; ok {
		ticketMap, ok := ticket.(map[string]interface{})
		if !ok {
			return fmt.Errorf("unexpected ticket type for ticket %s", ticketID)
		}
		ticketMap["state"] = "CONSUMED"
		return nil
	}
	return errors.New("ticket not found")
}

func (m *MockValidator) DisputeTicket(ticketID string) error {
	if m.disputeError != nil {
		return m.disputeError
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if ticket, ok := m.tickets[ticketID]; ok {
		ticketMap, ok := ticket.(map[string]interface{})
		if !ok {
			return fmt.Errorf("unexpected ticket type for ticket %s", ticketID)
		}
		ticketMap["state"] = "DISPUTED"
		return nil
	}
	return errors.New("ticket not found")
}

func (m *MockValidator) SeedTickets() (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	seeded := 0
	for i := 1; i <= 500; i++ {
		id := fmt.Sprintf("TICKET-%03d", i)
		if _, exists := m.tickets[id]; !exists {
			m.tickets[id] = map[string]interface{}{
				"id":    id,
				"state": "ISSUED",
			}
			seeded++
		}
	}
	return seeded, nil
}

func (m *MockValidator) GetTicket(ticketID string) (interface{}, error) {
	if m.getTicketErr != nil {
		return nil, m.getTicketErr
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	ticket, ok := m.tickets[ticketID]
	if !ok {
		return nil, errors.New("ticket not found")
	}
	return ticket, nil
}

func (m *MockValidator) GetAllTickets() ([]interface{}, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	tickets := make([]interface{}, 0, len(m.tickets))
	for _, ticket := range m.tickets {
		tickets = append(tickets, ticket)
	}
	return tickets, nil
}

func (m *MockValidator) GetStats() map[string]interface{} {
	return m.stats
}

func (m *MockValidator) GetPeers() ([]PeerInfo, error) {
	if m.getPeersErr != nil {
		return nil, m.getPeersErr
	}
	return []PeerInfo{
		{ID: "peer-1", Addrs: []string{"/ip4/127.0.0.1/tcp/4001"}},
		{ID: "peer-2", Addrs: []string{"/ip4/127.0.0.1/tcp/4002"}},
	}, nil
}

func (m *MockValidator) GetConfig() (interface{}, error) {
	if m.getConfigErr != nil {
		return nil, m.getConfigErr
	}
	return map[string]interface{}{
		"node_id": "test-node",
		"port":    4001,
	}, nil
}

func (m *MockValidator) GetConsensusLogs() ([]interface{}, error) {
	return []interface{}{}, nil
}

func (m *MockValidator) GetNodeCryptoInfo() map[string]interface{} {
	return map[string]interface{}{
		"node_id":    "test-node",
		"peer_id":    "test-peer-id",
		"public_key": "abcdef1234567890",
	}
}

func (m *MockValidator) GetStorageEntries() map[string]interface{} {
	return map[string]interface{}{
		"total_tickets": 0,
		"db_stats":      map[string]interface{}{},
	}
}

func (m *MockValidator) BlockPeer(peerID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.blockedPeer = peerID
	return nil
}

func (m *MockValidator) UnblockPeer(peerID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.unblockedPeer = peerID
	return nil
}

// TestDebugPeerEndpoints verifies that the test-only partition endpoints are
// registered only in debug mode and reach the validator.
func TestDebugPeerEndpoints(t *testing.T) {
	validator := NewMockValidator()
	server, err := NewServer(context.Background(), &Config{
		Address: "localhost",
		Port:    8080,
		Debug:   true,
	}, validator)
	require.NoError(t, err)

	body, err := json.Marshal(PeerRequest{PeerID: "peer-x"})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/debug/block-peer", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	server.router.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)

	req = httptest.NewRequest(http.MethodPost, "/api/v1/debug/unblock-peer", bytes.NewReader(body))
	rec = httptest.NewRecorder()
	server.router.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)

	validator.mu.RLock()
	assert.Equal(t, "peer-x", validator.blockedPeer)
	assert.Equal(t, "peer-x", validator.unblockedPeer)
	validator.mu.RUnlock()

	// Without debug, the endpoints must not exist.
	prod, err := NewServer(context.Background(), &Config{Address: "localhost", Port: 8080}, validator)
	require.NoError(t, err)
	req = httptest.NewRequest(http.MethodPost, "/api/v1/debug/block-peer", bytes.NewReader(body))
	rec = httptest.NewRecorder()
	prod.router.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

// TestWSOriginPolicy verifies loopback origins are only trusted when the
// server itself is bound to loopback.
func TestWSOriginPolicy(t *testing.T) {
	makeReq := func(origin, host string) *http.Request {
		req := httptest.NewRequest(http.MethodGet, "http://localhost/ws", nil)
		req.Host = host
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		return req
	}

	assert.True(t, checkWSOrigin(makeReq("", "localhost:8080"), "0.0.0.0"),
		"requests without an Origin are non-browser clients")
	assert.True(t, checkWSOrigin(makeReq("http://localhost:8080", "localhost:8080"), "0.0.0.0"),
		"same-origin requests are allowed")
	assert.False(t, checkWSOrigin(makeReq("http://localhost:3000", "validator.example:8080"), "0.0.0.0"),
		"a loopback origin must not be trusted by a remotely bound server")
	assert.True(t, checkWSOrigin(makeReq("http://localhost:3000", "127.0.0.1:8080"), "127.0.0.1"),
		"a loopback origin is allowed when the server is bound to loopback")
	assert.False(t, checkWSOrigin(makeReq("http://evil.example", "validator.example:8080"), "0.0.0.0"))
}

// TestEnableCORSGatesWildcard verifies the wildcard CORS header is opt-in.
func TestEnableCORSGatesWildcard(t *testing.T) {
	validator := NewMockValidator()

	off, err := NewServer(context.Background(), &Config{Address: "localhost", Port: 8080}, validator)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Header.Set("Origin", "http://example.com")
	rec := httptest.NewRecorder()
	off.router.ServeHTTP(rec, req)
	assert.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"))

	on, err := NewServer(context.Background(), &Config{
		Address:    "localhost",
		Port:       8080,
		EnableCORS: true,
	}, validator)
	require.NoError(t, err)
	rec = httptest.NewRecorder()
	on.router.ServeHTTP(rec, req)
	assert.Equal(t, "*", rec.Header().Get("Access-Control-Allow-Origin"))
}

// TestMetricsEndpoint verifies the Prometheus endpoint is reachable.
func TestMetricsEndpoint(t *testing.T) {
	server, _ := createTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	server.router.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
}

// Helper function to create a test server
func createTestServer(t *testing.T) (*Server, *MockValidator) {
	ctx := context.Background()
	validator := NewMockValidator()
	cfg := &Config{
		Address:    "localhost",
		Port:       8080,
		EnableCORS: true,
	}

	server, err := NewServer(ctx, cfg, validator)
	require.NoError(t, err)
	require.NotNil(t, server)

	return server, validator
}

// TestNewServer tests server creation
func TestNewServer(t *testing.T) {
	t.Run("CreateServerSuccessfully", func(t *testing.T) {
		ctx := context.Background()
		validator := NewMockValidator()
		cfg := &Config{
			Address:    "localhost",
			Port:       8080,
			EnableCORS: true,
		}

		server, err := NewServer(ctx, cfg, validator)
		require.NoError(t, err)
		require.NotNil(t, server)
		assert.Equal(t, "localhost:8080", server.httpServer.Addr)
		assert.NotNil(t, server.router)
		assert.NotNil(t, server.broadcast)
	})

	t.Run("CreateServerWithoutCORS", func(t *testing.T) {
		ctx := context.Background()
		validator := NewMockValidator()
		cfg := &Config{
			Address:    "0.0.0.0",
			Port:       9000,
			EnableCORS: false,
		}

		server, err := NewServer(ctx, cfg, validator)
		require.NoError(t, err)
		assert.Equal(t, "0.0.0.0:9000", server.httpServer.Addr)
	})
}

// TestValidateTicket tests ticket validation endpoint
func TestValidateTicket(t *testing.T) {
	t.Run("ValidateTicketSuccess", func(t *testing.T) {
		server, _ := createTestServer(t)

		reqBody := ValidateRequest{
			TicketID: "ticket-001",
			Data:     []byte("test-data"),
		}
		body, err := json.Marshal(reqBody)
		require.NoError(t, err)

		req := httptest.NewRequest("POST", "/api/v1/tickets/validate", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var resp Response
		err = json.Unmarshal(w.Body.Bytes(), &resp)
		require.NoError(t, err)
		assert.True(t, resp.Success)
		assert.Contains(t, resp.Message, "validated successfully")
	})

	t.Run("ValidateTicketMissingID", func(t *testing.T) {
		server, _ := createTestServer(t)

		reqBody := ValidateRequest{
			TicketID: "",
			Data:     []byte("test-data"),
		}
		body, err := json.Marshal(reqBody)
		require.NoError(t, err)

		req := httptest.NewRequest("POST", "/api/v1/tickets/validate", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)

		var resp Response
		err = json.Unmarshal(w.Body.Bytes(), &resp)
		require.NoError(t, err)
		assert.False(t, resp.Success)
		assert.Contains(t, resp.Error, "ticket_id is required")
	})

	t.Run("ValidateTicketInvalidJSON", func(t *testing.T) {
		server, _ := createTestServer(t)

		req := httptest.NewRequest("POST", "/api/v1/tickets/validate", bytes.NewReader([]byte("invalid-json")))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)

		var resp Response
		err := json.Unmarshal(w.Body.Bytes(), &resp)
		require.NoError(t, err)
		assert.False(t, resp.Success)
	})

	t.Run("ValidateTicketValidatorError", func(t *testing.T) {
		server, validator := createTestServer(t)
		validator.validateError = errors.New("validation failed")

		reqBody := ValidateRequest{
			TicketID: "ticket-001",
			Data:     []byte("test-data"),
		}
		body, err := json.Marshal(reqBody)
		require.NoError(t, err)

		req := httptest.NewRequest("POST", "/api/v1/tickets/validate", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusInternalServerError, w.Code)

		var resp Response
		err = json.Unmarshal(w.Body.Bytes(), &resp)
		require.NoError(t, err)
		assert.False(t, resp.Success)
		assert.Contains(t, resp.Error, "validation failed")
	})
}

// TestConsumeTicket tests ticket consumption endpoint
func TestConsumeTicket(t *testing.T) {
	t.Run("ConsumeTicketSuccess", func(t *testing.T) {
		server, validator := createTestServer(t)

		// First validate a ticket
		require.NoError(t, validator.ValidateTicket("ticket-002", []byte("test")))

		reqBody := ConsumeRequest{
			TicketID: "ticket-002",
		}
		body, err := json.Marshal(reqBody)
		require.NoError(t, err)

		req := httptest.NewRequest("POST", "/api/v1/tickets/consume", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var resp Response
		err = json.Unmarshal(w.Body.Bytes(), &resp)
		require.NoError(t, err)
		assert.True(t, resp.Success)
	})

	t.Run("ConsumeTicketMissingID", func(t *testing.T) {
		server, _ := createTestServer(t)

		reqBody := ConsumeRequest{
			TicketID: "",
		}
		body, err := json.Marshal(reqBody)
		require.NoError(t, err)

		req := httptest.NewRequest("POST", "/api/v1/tickets/consume", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("ConsumeTicketError", func(t *testing.T) {
		server, validator := createTestServer(t)
		validator.consumeError = errors.New("consume failed")

		reqBody := ConsumeRequest{
			TicketID: "ticket-999",
		}
		body, err := json.Marshal(reqBody)
		require.NoError(t, err)

		req := httptest.NewRequest("POST", "/api/v1/tickets/consume", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusInternalServerError, w.Code)
	})
}

// TestDisputeTicket tests ticket dispute endpoint
func TestDisputeTicket(t *testing.T) {
	t.Run("DisputeTicketSuccess", func(t *testing.T) {
		server, validator := createTestServer(t)

		// First validate a ticket
		require.NoError(t, validator.ValidateTicket("ticket-003", []byte("test")))

		reqBody := DisputeRequest{
			TicketID: "ticket-003",
		}
		body, err := json.Marshal(reqBody)
		require.NoError(t, err)

		req := httptest.NewRequest("POST", "/api/v1/tickets/dispute", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var resp Response
		err = json.Unmarshal(w.Body.Bytes(), &resp)
		require.NoError(t, err)
		assert.True(t, resp.Success)
	})

	t.Run("DisputeTicketMissingID", func(t *testing.T) {
		server, _ := createTestServer(t)

		reqBody := DisputeRequest{
			TicketID: "",
		}
		body, err := json.Marshal(reqBody)
		require.NoError(t, err)

		req := httptest.NewRequest("POST", "/api/v1/tickets/dispute", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)
	})
}

// TestTicketActionDataField pins the per-endpoint decoding contract of the
// ticket mutation endpoints: the validate endpoint decodes the "data" field
// as base64 and must reject a malformed value, while the consume and dispute
// endpoints ignore that field entirely and must not fail to decode because
// of it.
func TestTicketActionDataField(t *testing.T) {
	// The data value below is not valid base64, so decoding it into a
	// []byte fails. Only the validate endpoint reads that field.
	malformedBody := []byte(`{"ticket_id":"ticket-010","data":"!!!not-base64!!!"}`)

	t.Run("ValidateRejectsMalformedData", func(t *testing.T) {
		server, _ := createTestServer(t)

		req := httptest.NewRequest("POST", "/api/v1/tickets/validate", bytes.NewReader(malformedBody))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)

		var resp Response
		err := json.Unmarshal(w.Body.Bytes(), &resp)
		require.NoError(t, err)
		assert.False(t, resp.Success)
		assert.Equal(t, "Invalid request body", resp.Error)
	})

	t.Run("ConsumeIgnoresMalformedData", func(t *testing.T) {
		server, validator := createTestServer(t)
		require.NoError(t, validator.ValidateTicket("ticket-010", []byte("test")))

		req := httptest.NewRequest("POST", "/api/v1/tickets/consume", bytes.NewReader(malformedBody))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var resp Response
		err := json.Unmarshal(w.Body.Bytes(), &resp)
		require.NoError(t, err)
		assert.True(t, resp.Success)
		assert.Equal(t, "Ticket consumed successfully", resp.Message)

		// The request must have reached the validator, which consumed the
		// ticket it was given.
		ticket, err := validator.GetTicket("ticket-010")
		require.NoError(t, err)
		ticketMap, ok := ticket.(map[string]interface{})
		require.True(t, ok)
		assert.Equal(t, "CONSUMED", ticketMap["state"])
	})

	t.Run("DisputeIgnoresMalformedData", func(t *testing.T) {
		server, validator := createTestServer(t)
		require.NoError(t, validator.ValidateTicket("ticket-010", []byte("test")))

		req := httptest.NewRequest("POST", "/api/v1/tickets/dispute", bytes.NewReader(malformedBody))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var resp Response
		err := json.Unmarshal(w.Body.Bytes(), &resp)
		require.NoError(t, err)
		assert.True(t, resp.Success)
		assert.Equal(t, "Ticket disputed successfully", resp.Message)

		// The request must have reached the validator, which disputed the
		// ticket it was given.
		ticket, err := validator.GetTicket("ticket-010")
		require.NoError(t, err)
		ticketMap, ok := ticket.(map[string]interface{})
		require.True(t, ok)
		assert.Equal(t, "DISPUTED", ticketMap["state"])
	})
}

// TestGetTicket tests retrieving a single ticket
func TestGetTicket(t *testing.T) {
	t.Run("GetTicketSuccess", func(t *testing.T) {
		server, validator := createTestServer(t)

		// Add a ticket
		require.NoError(t, validator.ValidateTicket("ticket-004", []byte("test")))

		req := httptest.NewRequest("GET", "/api/v1/tickets/ticket-004", http.NoBody)
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var resp Response
		err := json.Unmarshal(w.Body.Bytes(), &resp)
		require.NoError(t, err)
		assert.True(t, resp.Success)
		assert.NotNil(t, resp.Data)
	})

	t.Run("GetTicketNotFound", func(t *testing.T) {
		server, _ := createTestServer(t)

		req := httptest.NewRequest("GET", "/api/v1/tickets/non-existent", http.NoBody)
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusNotFound, w.Code)

		var resp Response
		err := json.Unmarshal(w.Body.Bytes(), &resp)
		require.NoError(t, err)
		assert.False(t, resp.Success)
	})

	t.Run("GetTicketValidatorError", func(t *testing.T) {
		server, validator := createTestServer(t)
		validator.getTicketErr = errors.New("database error")

		req := httptest.NewRequest("GET", "/api/v1/tickets/ticket-005", http.NoBody)
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusNotFound, w.Code)
	})
}

// TestGetAllTickets tests retrieving all tickets
func TestGetAllTickets(t *testing.T) {
	t.Run("GetAllTicketsSuccess", func(t *testing.T) {
		server, validator := createTestServer(t)

		// Add multiple tickets
		require.NoError(t, validator.ValidateTicket("ticket-1", []byte("test1")))
		require.NoError(t, validator.ValidateTicket("ticket-2", []byte("test2")))
		require.NoError(t, validator.ValidateTicket("ticket-3", []byte("test3")))

		req := httptest.NewRequest("GET", "/api/v1/tickets", http.NoBody)
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var resp Response
		err := json.Unmarshal(w.Body.Bytes(), &resp)
		require.NoError(t, err)
		assert.True(t, resp.Success)

		tickets, ok := resp.Data.([]interface{})
		require.True(t, ok)
		assert.Len(t, tickets, 3)
	})

	t.Run("GetAllTicketsEmpty", func(t *testing.T) {
		server, _ := createTestServer(t)

		req := httptest.NewRequest("GET", "/api/v1/tickets", http.NoBody)
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var resp Response
		err := json.Unmarshal(w.Body.Bytes(), &resp)
		require.NoError(t, err)
		assert.True(t, resp.Success)
	})
}

// TestGetStatus tests status endpoint
func TestGetStatus(t *testing.T) {
	t.Run("GetStatusSuccess", func(t *testing.T) {
		server, _ := createTestServer(t)

		req := httptest.NewRequest("GET", "/api/v1/status", http.NoBody)
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var resp Response
		err := json.Unmarshal(w.Body.Bytes(), &resp)
		require.NoError(t, err)
		assert.True(t, resp.Success)

		data, ok := resp.Data.(map[string]interface{})
		require.True(t, ok)
		assert.Equal(t, "running", data["status"])
		assert.Contains(t, data, "timestamp")
	})
}

// TestGetStats tests stats endpoint
func TestGetStats(t *testing.T) {
	t.Run("GetStatsSuccess", func(t *testing.T) {
		server, _ := createTestServer(t)

		req := httptest.NewRequest("GET", "/api/v1/stats", http.NoBody)
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var resp Response
		err := json.Unmarshal(w.Body.Bytes(), &resp)
		require.NoError(t, err)
		assert.True(t, resp.Success)
		assert.NotNil(t, resp.Data)
	})
}

// TestGetPeers tests peers endpoint
func TestGetPeers(t *testing.T) {
	t.Run("GetPeersSuccess", func(t *testing.T) {
		server, _ := createTestServer(t)

		req := httptest.NewRequest("GET", "/api/v1/peers", http.NoBody)
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var resp Response
		err := json.Unmarshal(w.Body.Bytes(), &resp)
		require.NoError(t, err)
		assert.True(t, resp.Success)
		assert.NotNil(t, resp.Data)
	})

	t.Run("GetPeersError", func(t *testing.T) {
		server, validator := createTestServer(t)
		validator.getPeersErr = errors.New("failed to get peers")

		req := httptest.NewRequest("GET", "/api/v1/peers", http.NoBody)
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusInternalServerError, w.Code)
	})
}

// TestGetConfig tests config endpoint
func TestGetConfig(t *testing.T) {
	t.Run("GetConfigSuccess", func(t *testing.T) {
		server, _ := createTestServer(t)

		req := httptest.NewRequest("GET", "/api/v1/config", http.NoBody)
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var resp Response
		err := json.Unmarshal(w.Body.Bytes(), &resp)
		require.NoError(t, err)
		assert.True(t, resp.Success)
		assert.NotNil(t, resp.Data)
	})

	t.Run("GetConfigError", func(t *testing.T) {
		server, validator := createTestServer(t)
		validator.getConfigErr = errors.New("config error")

		req := httptest.NewRequest("GET", "/api/v1/config", http.NoBody)
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusInternalServerError, w.Code)
	})
}

// TestHealthCheck tests health check endpoint
func TestHealthCheck(t *testing.T) {
	t.Run("HealthCheckSuccess", func(t *testing.T) {
		server, _ := createTestServer(t)

		req := httptest.NewRequest("GET", "/health", http.NoBody)
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var resp map[string]string
		err := json.Unmarshal(w.Body.Bytes(), &resp)
		require.NoError(t, err)
		assert.Equal(t, "healthy", resp["status"])
	})
}

// TestCORSMiddleware tests CORS headers
func TestCORSMiddleware(t *testing.T) {
	t.Run("CORSHeadersPresent", func(t *testing.T) {
		server, _ := createTestServer(t)

		req := httptest.NewRequest("GET", "/api/v1/status", http.NoBody)
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, "*", w.Header().Get("Access-Control-Allow-Origin"))
		assert.Contains(t, w.Header().Get("Access-Control-Allow-Methods"), "GET")
		assert.Contains(t, w.Header().Get("Access-Control-Allow-Methods"), "POST")
	})

	t.Run("OPTIONSRequest", func(t *testing.T) {
		server, _ := createTestServer(t)

		req := httptest.NewRequest("OPTIONS", "/api/v1/tickets/validate", http.NoBody)
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
	})
}

// TestBroadcast tests WebSocket broadcast functionality
func TestBroadcast(t *testing.T) {
	t.Run("BroadcastMessage", func(t *testing.T) {
		server, _ := createTestServer(t)

		// Start broadcast loop in background
		go server.broadcastLoop()

		msg := map[string]interface{}{
			"type": "test",
			"data": "hello",
		}

		// Should not block
		server.Broadcast(msg)
		time.Sleep(10 * time.Millisecond)
	})

	t.Run("BroadcastChannelFull", func(t *testing.T) {
		server, _ := createTestServer(t)

		// Fill the broadcast channel (capacity is 100)
		for i := 0; i < 110; i++ {
			server.Broadcast(map[string]interface{}{"index": i})
		}

		// Should not panic when channel is full
		assert.NotPanics(t, func() {
			server.Broadcast(map[string]interface{}{"overflow": true})
		})
	})
}

// TestServerClose tests server shutdown
func TestServerClose(t *testing.T) {
	t.Run("CloseServerSuccessfully", func(t *testing.T) {
		ctx := context.Background()
		validator := NewMockValidator()
		cfg := &Config{
			Address:    "localhost",
			Port:       8888,
			EnableCORS: true,
		}

		server, err := NewServer(ctx, cfg, validator)
		require.NoError(t, err)

		// Start server
		err = server.Start()
		require.NoError(t, err)

		// Give it a moment to start
		time.Sleep(100 * time.Millisecond)

		// Close server
		err = server.Close()
		assert.NoError(t, err)
	})
}

// TestConcurrentRequests tests concurrent API requests
func TestConcurrentRequests(t *testing.T) {
	t.Run("ConcurrentValidations", func(t *testing.T) {
		server, _ := createTestServer(t)

		done := make(chan bool)
		for i := 0; i < 10; i++ {
			go func(id int) {
				reqBody := ValidateRequest{
					TicketID: "concurrent-" + string(rune('0'+id)),
					Data:     []byte("test"),
				}
				body, err := json.Marshal(reqBody)
				assert.NoError(t, err)

				req := httptest.NewRequest("POST", "/api/v1/tickets/validate", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()

				server.router.ServeHTTP(w, req)
				assert.Equal(t, http.StatusOK, w.Code)
				done <- true
			}(i)
		}

		// Wait for all requests
		for i := 0; i < 10; i++ {
			<-done
		}
	})
}

// TestWebSocketConnection tests WebSocket connectivity
func TestWebSocketConnection(t *testing.T) {
	t.Run("WebSocketUpgrade", func(t *testing.T) {
		server, _ := createTestServer(t)

		// Start server
		go server.broadcastLoop()

		// Create test WebSocket server
		testServer := httptest.NewServer(server.router)
		defer testServer.Close()

		// Convert http://127.0.0.1 to ws://127.0.0.1
		wsURL := "ws" + testServer.URL[4:] + "/ws"

		// Connect to WebSocket
		ws, handshakeResp, err := websocket.DefaultDialer.Dial(wsURL, nil)
		if handshakeResp != nil && handshakeResp.Body != nil {
			defer func() {
				if cerr := handshakeResp.Body.Close(); cerr != nil {
					t.Logf("failed to close websocket handshake response body: %v", cerr)
				}
			}()
		}
		if err != nil {
			t.Skipf("WebSocket connection failed (expected in test environment): %v", err)
			return
		}
		defer func() {
			if err := ws.Close(); err != nil {
				t.Logf("failed to close websocket connection: %v", err)
			}
		}()

		// Verify connection registered
		server.wsMu.RLock()
		clientCount := len(server.wsClients)
		server.wsMu.RUnlock()

		assert.Equal(t, 1, clientCount)
	})
}

// TestMethodNotAllowed tests that wrong HTTP methods are rejected
func TestMethodNotAllowed(t *testing.T) {
	t.Run("GetOnPostEndpoint", func(t *testing.T) {
		server, _ := createTestServer(t)

		req := httptest.NewRequest("GET", "/api/v1/tickets/validate", http.NoBody)
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		// Should not be 200 OK
		assert.NotEqual(t, http.StatusOK, w.Code)
	})

	t.Run("PostOnGetEndpoint", func(t *testing.T) {
		server, _ := createTestServer(t)

		req := httptest.NewRequest("POST", "/api/v1/status", http.NoBody)
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		// Should not be 200 OK
		assert.NotEqual(t, http.StatusOK, w.Code)
	})
}

// TestResponseFormats tests response structure
func TestResponseFormats(t *testing.T) {
	t.Run("SuccessResponseFormat", func(t *testing.T) {
		server, validator := createTestServer(t)
		require.NoError(t, validator.ValidateTicket("ticket-format", []byte("test")))

		req := httptest.NewRequest("GET", "/api/v1/tickets/ticket-format", http.NoBody)
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		var resp Response
		err := json.Unmarshal(w.Body.Bytes(), &resp)
		require.NoError(t, err)

		assert.True(t, resp.Success)
		assert.NotEmpty(t, resp.Message)
		assert.NotNil(t, resp.Data)
		assert.Empty(t, resp.Error)
	})

	t.Run("ErrorResponseFormat", func(t *testing.T) {
		server, _ := createTestServer(t)

		req := httptest.NewRequest("GET", "/api/v1/tickets/non-existent", http.NoBody)
		w := httptest.NewRecorder()

		server.router.ServeHTTP(w, req)

		var resp Response
		err := json.Unmarshal(w.Body.Bytes(), &resp)
		require.NoError(t, err)

		assert.False(t, resp.Success)
		assert.NotEmpty(t, resp.Error)
	})
}
