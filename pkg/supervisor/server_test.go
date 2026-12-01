package supervisor

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestSupervisorWSOriginPolicy verifies loopback origins are only trusted when
// the supervisor itself is bound to loopback.
func TestSupervisorWSOriginPolicy(t *testing.T) {
	makeReq := func(origin, host string) *http.Request {
		req := httptest.NewRequest(http.MethodGet, "http://localhost/ws", nil)
		req.Host = host
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		return req
	}

	assert.True(t, checkSupervisorWSOrigin(makeReq("", "localhost:8080"), "0.0.0.0"),
		"requests without an Origin are non-browser clients")
	assert.True(t, checkSupervisorWSOrigin(makeReq("http://localhost:8080", "localhost:8080"), "0.0.0.0"),
		"same-origin requests are allowed")
	assert.False(t, checkSupervisorWSOrigin(makeReq("http://localhost:3000", "supervisor.example:8080"), "0.0.0.0"),
		"a loopback origin must not be trusted by a remotely bound supervisor")
	assert.True(t, checkSupervisorWSOrigin(makeReq("http://localhost:3000", "127.0.0.1:8080"), "127.0.0.1"),
		"a loopback origin is allowed when the supervisor is bound to loopback")
	assert.False(t, checkSupervisorWSOrigin(makeReq("http://evil.example", "supervisor.example:8080"), "0.0.0.0"))
}
