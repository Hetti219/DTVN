package supervisor

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResultRegexMatchesSimulatorOutput verifies that the lines printed by the
// simulator's PrintResults are matched by the parser.
func TestResultRegexMatchesSimulatorOutput(t *testing.T) {
	lines := []struct {
		line string
		key  string
	}{
		{"Total Tickets: 20", "Total Tickets"},
		{"Average Latency: 123.45", "Average Latency"},
		{"Byzantine Detected: 3", "Byzantine Detected"},
		{"Success Rate: 95.00%", "Success Rate"},
	}

	for _, tc := range lines {
		matches := resultRegex.FindStringSubmatch(tc.line)
		require.Len(t, matches, 3, "line %q must be parseable", tc.line)
		assert.Equal(t, tc.key, matches[1])
	}
}

// TestParseResultLineRecognizesSimulatorFields verifies the new result fields
// are decoded into SimulatorResults.
func TestParseResultLineRecognizesSimulatorFields(t *testing.T) {
	controller := &SimulatorController{}

	controller.parseResultLine("Total Tickets", "20")
	controller.parseResultLine("Successful Rounds", "18")
	controller.parseResultLine("Average Latency", "123.45")
	controller.parseResultLine("Byzantine Detected", "3")
	controller.parseResultLine("Success Rate", "90.00%")

	require.NotNil(t, controller.results)
	assert.Equal(t, 20, controller.results.TotalTickets)
	assert.Equal(t, 18, controller.results.SuccessfulRounds)
	assert.Equal(t, 123.45, controller.results.AverageLatencyMs)
	assert.Equal(t, 3, controller.results.ByzantineDetected)
	assert.Equal(t, 90.0, controller.results.SuccessRate)
}

// TestParseProgressLine verifies the progress regex still matches the
// simulator's progress output.
func TestParseProgressLine(t *testing.T) {
	matches := progressRegex.FindStringSubmatch(
		"Progress: 10/100 tickets | Rounds: 10 | Success: 9 | Failed: 1")
	require.Len(t, matches, 6)

	progress, ok := parseProgressLine(matches)
	require.True(t, ok)
	assert.Equal(t, 10, progress.CurrentTicket)
	assert.Equal(t, 100, progress.TotalTickets)
	assert.Equal(t, 10, progress.ConsensusRounds)
	assert.Equal(t, 9, progress.SuccessfulRounds)
	assert.Equal(t, 1, progress.FailedRounds)
}
